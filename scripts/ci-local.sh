#!/usr/bin/env bash
# CI-parity validation runner — mirrors the steps in `.github/workflows/ci.yml`
# so developers and pipeline skills can verify a change locally before pushing.
#
# Prints a summary of each check and exits non-zero on the first failure so the
# caller (shell, skill, CI hook) can fail loudly. The motivating incident: a
# format-drift PR slipped past feature-dev because its validation swallowed
# non-zero exits.
#
# ── Concurrency: CONCURRENT GATES ARE SUPPORTED, ON A SHARED BUDGET (#1983) ──
#
# Running several gates at once, one per worktree, is a capability this
# workspace is designed around: ADR-013 writes branches in parallel and each one
# gates itself, and #855 made the expensive publication-boundary family
# concurrency-safe on purpose. Serialising the gate would remove that, so it is
# NOT what this script does. THE ANSWER IS NOT A LOCK.
# `nightgauge ci gate-run` does guard one gate per WORKTREE (#3207): two gates
# on one worktree's tree are duplicates, and a gate on a stale tree is void.
# Gates in different worktrees still run concurrently on the shared budget.
#
# WHAT REGRESSED, because the property held from #855 (2026-08-24) until it
# quietly stopped: #1217/#1219 (2026-08-30) took this gate from `189% cpu,
# 14m38s` — serial, three of which coexist on a 12-core box without noticing
# each other — to `413% cpu, 7m10s`, by running eleven read-only steps as a
# bounded concurrent group. The bound, `CI_LOCAL_JOBS=4`, is PER PROCESS. Three
# gates therefore ask for 12 heavy slots, including three `go test ./...`, three
# `go test -race ./...` and three full vitest runs. Measured result: load 58 on
# 12 cores, and children killed before they could record an exit code. Nothing
# about the tree raced; the MACHINE ran out. #1219's own audit was per-gate and
# never considered a second gate, and #1697 (a shared sandbox root) is the same
# omission one layer down.
#
# WHAT THIS DOES — the job budget is machine-wide instead of per-process. Slots
# live in one directory keyed on the repository's shared git dir, so N gates
# share CI_LOCAL_JOBS heavy steps in total and each of them still overlaps its
# own serial spine. Gates stay parallel; the box stops being oversubscribed.
# `CI_LOCAL_JOBS` sets the machine-wide number. A slot is reclaimed only when
# its owner pid is dead, never on age (#1697's cleanup deleted a LIVE sandbox on
# an age rule).
#
# WHAT WAS REJECTED — a single-instance lock. It would contradict #855 and the
# program office's standing guidance ("do not serialize on the gate"), and it
# would answer a resource-accounting bug by removing a capability. Also rejected:
# hermetic per-run sandboxes as the general fix, since they address tree sharing,
# which is not what failed here, and they leave the oversubscription untouched.
set -u

REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$REPO_ROOT"

# bash 3.2 (macOS /bin/bash) hung this gate rather than failing it (#3127): exit
# 2, before any step and anything bash-4-only, with the fix named.
# shellcheck source=lib/require-bash4.sh
. "$REPO_ROOT/scripts/lib/require-bash4.sh"
require_bash4 ci-local.sh

# ── Variables CI never has (#2524) ───────────────────────────────────────────
#
# The gate is CI parity, so it must not hand its steps variables GitHub Actions
# never sets. A pipeline stage exports these, and on a clean origin/main they
# turned steps red:
#
#   NIGHTGAUGE_HOST_CI    extension (#2514). CIHost reads it ahead of CI, so a
#                         leaked value flips the Go CI-auth tests.
#   NIGHTGAUGE_SKILL_DIR  stage runner. StageExecutor searches it first, so
#                         pipelineSelectExecutor.test.ts reads the real skill.
#   ELECTRON_RUN_AS_NODE  VS Code extension host. Electron starts as plain node
#                         and the VSCode host smoke tests fail.
#   the stage's identity  NIGHTGAUGE_ADAPTER and the names after it (#4552). On
#   and homes             an OpenCode stage, 31 Go tests and 2 extension tests
#                         read them as the operator's configuration and failed.
#   OpenCode's per-run    the prefixes below and two names (#4552). The plugin's
#   settings              own tests loaded it with the live run's sentinel path,
#                         rewrote that file, and so failed the running stage.
#   XDG_STATE_HOME        OpenCode's per-run root (#4552). It outranks HOME for
#                         the machine state, so a test with a temporary HOME
#                         still wrote its fake exhausted GitHub quota where the
#                         other tests read theirs, and they waited it out.
#
# CI itself is kept: GitHub sets it, so passing it through is parity. So are
# NIGHTGAUGE_BIN and NIGHTGAUGE_GATE_RUN_ID, which the gate reads. The scrub
# runs before argument parsing so every probe sees the scrubbed environment too.
CI_ABSENT_ENV=(
  NIGHTGAUGE_HOST_CI NIGHTGAUGE_SKILL_DIR ELECTRON_RUN_AS_NODE
  NIGHTGAUGE_ADAPTER NIGHTGAUGE_STAGE NIGHTGAUGE_DISPATCH_MODEL NIGHTGAUGE_ISSUE_NUMBER
  NIGHTGAUGE_REPO NIGHTGAUGE_TARGET_REPO NIGHTGAUGE_RUN_ID NIGHTGAUGE_CONTEXT_FILE
  NIGHTGAUGE_OUTPUT_FILE NIGHTGAUGE_KNOWLEDGE_DIR NIGHTGAUGE_CONFIG_HOME NIGHTGAUGE_STATE_HOME
  NIGHTGAUGE_EXPERIMENTAL_OPENCODE OPENCODE_MODELS_PATH OPENCODE_SERVER_PASSWORD
  XDG_STATE_HOME
)
for ci_absent_prefix in NIGHTGAUGE_OPENCODE_ OPENCODE_CONFIG OPENCODE_DISABLE_; do
  while IFS= read -r ci_absent_name; do
    CI_ABSENT_ENV+=("$ci_absent_name")
  done < <(compgen -e "$ci_absent_prefix")
done
unset ci_absent_prefix ci_absent_name "${CI_ABSENT_ENV[@]}"

# ── Fixture commits are never signed (#3127) ─────────────────────────────────
#
# Suites build throwaway repositories and commit into them. A user's global
# `commit.gpgsign=true` with no key loaded failed five suites on a new machine,
# none of them about signing. GIT_CONFIG_COUNT outranks every config file, so
# append (never replace) commit/tag.gpgsign=false for every step this gate runs.
disable_fixture_signing() {
  local n="${GIT_CONFIG_COUNT:-0}"
  case "$n" in '' | *[!0-9]*) n=0 ;; esac
  export "GIT_CONFIG_KEY_$n=commit.gpgsign" "GIT_CONFIG_VALUE_$n=false"
  export "GIT_CONFIG_KEY_$((n + 1))=tag.gpgsign" "GIT_CONFIG_VALUE_$((n + 1))=false"
  export GIT_CONFIG_COUNT=$((n + 2))
}
disable_fixture_signing

LIST_STEPS=0
# `--env-probe` reports, from a CHILD process, whether each CI_ABSENT_ENV name
# is set, and runs no steps. It is the regression test for the scrub: drop the
# `unset` above and the probe prints `NAME=set` for whatever the caller leaked.
ENV_PROBE=0
# `--budget-probe` prints the heavy-step budget and where it came from (#3127).
BUDGET_PROBE=0
# `--slot-probe [seconds]` takes one heavy-step slot from the machine-wide
# budget, reports how many were in use when it got one, holds it for `seconds`
# (default 0) and hands it back. It exists so the concurrency contract is
# testable in seconds instead of by running two 7-minute gates, and it doubles
# as the operator's answer to "what else is running right now?".
SLOT_PROBE=0
SLOT_PROBE_HOLD=0
RELEASE_PROBE=0
# `--group-probe <count> <seconds>` runs `count` trivial steps through the REAL
# `run_group`/`run_group_wait` pair and reports the greatest number of slots ever
# held at once, plus the failure accounting. It is the regression test for the
# two properties that broke: the budget is machine-wide (revert the throttle to
# `jobs -rp` and the observed maximum exceeds CI_LOCAL_JOBS), and a grouped child
# that dies without recording an exit code is reported as an INFRASTRUCTURE
# error rather than as a check that asserted false.
GROUP_PROBE=0
GROUP_PROBE_HOLD=2
# `--changed` (#1985) is the OPT-IN change-scoped fast path. Default OFF, and it
# must stay that way: the repository rule is "run the complete local gate once
# before every push", and a silently-scoped default would weaken that rule
# everywhere while looking identical in the output. With no flag this script
# behaves exactly as it did before #1985 — every step, unconditionally.
CHANGED_SCOPE=0
# `--scope-probe` prints the derived change scope and the Go decision the gate
# WOULD make with the flags it was given, and runs no steps. Same purpose as
# `--slot-probe`: make the contract assertable in milliseconds instead of by
# running a 10-minute gate twice. It deliberately does NOT imply `--changed`, so
# `--scope-probe` alone is the direct assertion that the DEFAULT scopes nothing.
SCOPE_PROBE=0
# `--summary-probe` drives the real skip/verdict reporting with one passing step
# and one skipped step, and exits. It is the regression test for the property
# that a skipped step is a THIRD state: revert the verdict to the unconditional
# "✓ All CI-parity checks passed." and this probe's output says so.
# `--summary-probe fail` adds one step that really fails: the gate's exit code
# must then be non-zero, never a printed "N check(s) failed" over exit 0 (#1494).
SUMMARY_PROBE=0
SUMMARY_PROBE_FAIL=0
# `--timing-probe` runs one fast serial step and one 3-second grouped step
# through the REAL runners and prints the REAL timing summary (#3143). The
# summed serial time must count the serial step only: the grouped step ran
# beside the chain, so adding it would hide the critical path again.
# `--timing-probe fail` makes the grouped step fail, so the verdict must name it
# with its log path exactly as it names a failed serial step.
TIMING_PROBE=0
TIMING_PROBE_FAIL=0
# `--fallback-probe` drives the inline fallback (#3143) at whatever CI_LOCAL_JOBS
# the caller sets (the test uses 1): a 3-second `--wait` step takes the slot, a
# light grouped step then finds none and must run inline as a serial step, and a
# second `--wait` step must block until the slot frees, which the summary's
# `Slot waits:` line counts. `--fallback-probe fail` makes the inline step fail.
FALLBACK_PROBE=0
FALLBACK_PROBE_FAIL=0
# `--deps-probe DIR` prints the dependency-bootstrap decision for DIR and exits
# (#2562), so scripts/test-ci-local-bootstrap.sh asserts it without running npm.
DEPS_PROBE=""
# `--no-reuse` runs the gate even when the ledger says this exact tree passed.
NO_REUSE=0
# `--ledger-probe pass|fail|skip` drives the real ledger calls around one trivial
# step, so scripts/test-ci-local-gate-reuse.sh asserts what a run records without
# running the gate (#2784).
LEDGER_PROBE=""
# `--fast` runs only the steps marked `--fast` on their own run_step/run_group
# call (#2847): cheap static checks that need no build. It is not a gate: it
# opens no ledger run (so it is never counted, and never reused as a pass) and
# skips the machine-state backstop. With `--list-steps` it lists that subset.
# The subset is read from the calls themselves, so there is no second list.
FAST_MODE=0
# `--ts-scope-probe` prints the fast TypeScript typecheck decision for each
# workspace package and exits, so scripts/test-ci-local-fast-typecheck.sh asserts
# the derivation without running a gate (#2847).
TS_SCOPE_PROBE=0
while [ "$#" -gt 0 ]; do
  case "$1" in
    --list-steps) LIST_STEPS=1; shift ;;
    --fast) FAST_MODE=1; shift ;;
    --env-probe) ENV_PROBE=1; shift ;;
    --budget-probe) BUDGET_PROBE=1; shift ;;
    --changed) CHANGED_SCOPE=1; shift ;;
    --no-reuse) NO_REUSE=1; shift ;;
    --ledger-probe) LEDGER_PROBE="${2:-pass}"; shift; [ "$#" -gt 0 ] && shift ;;
    --scope-probe) SCOPE_PROBE=1; shift ;;
    --ts-scope-probe) TS_SCOPE_PROBE=1; shift ;;
    --summary-probe)
      SUMMARY_PROBE=1
      shift
      case "${1:-}" in fail) SUMMARY_PROBE_FAIL=1; shift ;; esac
      ;;
    --timing-probe)
      TIMING_PROBE=1
      shift
      case "${1:-}" in fail) TIMING_PROBE_FAIL=1; shift ;; esac
      ;;
    --fallback-probe)
      FALLBACK_PROBE=1
      shift
      case "${1:-}" in fail) FALLBACK_PROBE_FAIL=1; shift ;; esac
      ;;
    --slot-probe)
      SLOT_PROBE=1
      shift
      case "${1:-}" in [0-9]*) SLOT_PROBE_HOLD="$1"; shift ;; esac
      ;;
    --release-probe) RELEASE_PROBE=1; shift ;;
    --deps-probe) DEPS_PROBE="${2:-.}"; shift; [ "$#" -gt 0 ] && shift ;;
    --group-probe)
      shift
      case "${1:-}" in [0-9]*) GROUP_PROBE="$1"; shift ;; *) GROUP_PROBE=4 ;; esac
      case "${1:-}" in [0-9]*) GROUP_PROBE_HOLD="$1"; shift ;; esac
      ;;
    *) shift ;;
  esac
done

# ── Dependency bootstrap decision (#2562) ────────────────────────────────────
# A fresh worktree has no node_modules, so run 1 of the gate in a new
# feature-validate worktree failed every npm step on missing dependencies, not on
# the change. Prints why `npm ci` is needed in $1, or nothing when it is not.
# npm writes node_modules/.package-lock.json on install; it being older than
# package-lock.json means the lock moved since the last install.
deps_bootstrap_reason() {
  local dir="$1"
  [ -f "$dir/package-lock.json" ] || return 0
  if [ ! -d "$dir/node_modules" ]; then
    echo "node_modules is missing"
  elif [ ! -f "$dir/node_modules/.package-lock.json" ]; then
    echo "node_modules has no install record (node_modules/.package-lock.json)"
  elif [ "$dir/package-lock.json" -nt "$dir/node_modules/.package-lock.json" ]; then
    echo "package-lock.json is newer than the last install"
  fi
}

if [ -n "$DEPS_PROBE" ]; then
  reason="$(deps_bootstrap_reason "$DEPS_PROBE")"
  if [ -n "$reason" ]; then echo "install: $reason"; else echo "skip"; fi
  exit 0
fi

if [ "$ENV_PROBE" -eq 1 ]; then
  probe_env="$(env)"
  for name in "${CI_ABSENT_ENV[@]}"; do
    if grep -q "^${name}=" <<<"$probe_env"; then echo "${name}=set"; else echo "${name}=unset"; fi
  done
  # What a step's `git` sees for signing, read from a child (#3127).
  for key in commit.gpgsign tag.gpgsign core.abbrev; do
    echo "${key}=$(git config --get "$key" 2>/dev/null)"
  done
  exit 0
fi

# ── The change scope, and the Go decision (#1985) ────────────────────────────
#
# Only consulted under `--changed`. Without the flag every function here is
# defined and never called, and the gate runs exactly what it ran before.
#
# WHY. PR CI re-runs the complete suite on every pull request regardless, so the
# local gate's full run buys the answer earlier, not extra safety. For a diff
# that provably cannot reach Go it buys nothing at all, while holding heavy slots
# other gates on this machine are waiting for (see the budget below). A local
# false negative therefore costs a CI round trip, never a bad merge — which is
# what makes this a fast path rather than a loosening of the standard.
#
# WHAT IS NEVER SKIPPED, whatever the scope: the generated-file drift checks, the
# changelog contract, the publication boundary, and the credential scan. They are
# cheap and their failure modes are not confined to the language that changed.
#
# FAIL CLOSED. Every branch that cannot answer "did a Go input change?" — no
# `origin/main`, a git that will not run, an empty derivation — answers "run
# them". The only way to skip is a positively-derived empty Go intersection.

# The changed path set: the branch against origin/main PLUS the working tree.
# The working tree half is not optional — this gate is run BECAUSE you have
# uncommitted work, and scoping on the committed diff alone would skip the Go
# suites for an unstaged `.go` edit.
changed_paths() {
  {
    git diff --name-only origin/main...HEAD 2>/dev/null || true
    git diff --name-only HEAD 2>/dev/null || true
    git diff --name-only --cached 2>/dev/null || true
    git ls-files --others --exclude-standard 2>/dev/null || true
  } | sed '/^$/d' | sort -u
}

# Directories holding a tracked `.go` file. A non-Go file that sits in a Go
# package directory — `internal/terminalkind/table.json`, a `testdata/` golden —
# is a Go input even though its extension says otherwise.
go_package_dirs() {
  git ls-files -- '*.go' 2>/dev/null |
    awk '{ if (index($0, "/")) { sub(/\/[^\/]*$/, ""); print } else { print "." } }' |
    sort -u
}

# `//go:embed` targets, resolved against the directory of the file that declares
# them. This is how `internal/adaptercompat/manifests/*.json` and
# `internal/setup/templates/*` are found: they are compiled INTO the binary, so
# editing one changes Go behaviour while touching no `.go` file.
go_embed_globs() {
  git grep -I -n -- '//go:embed' -- '*.go' 2>/dev/null |
    while IFS= read -r hit; do
      local file rest dir pat
      file="${hit%%:*}"
      rest="${hit#*//go:embed }"
      dir="$(dirname "$file")"
      for pat in $rest; do
        case "$pat" in ''|'//'*) continue ;; esac
        printf '%s/%s\n%s/%s/*\n' "$dir" "$pat" "$dir" "$pat"
      done
    done | sort -u
}

# Codegen inputs AND outputs, derived rather than hardcoded.
#
# Two sources, both read from the tree so a new generator is picked up without
# editing this script:
#   1. Makefile recipes that `go run ./cmd/...` — every path-shaped token on the
#      recipe's lines that exists in the tree.
#   2. Path-shaped string literals in the generator sources themselves
#      (`cmd/*gen*/`, `*/codegen/`), which is where the flag DEFAULTS live —
#      `cmd/ipc-codegen/main.go` names
#      `packages/nightgauge/src/services/IpcClient.generated.ts`, and
#      `internal/terminalkind/codegen/codegen.go` names the SDK module and the
#      behaviour golden it renders.
#
# Outputs are deliberately included alongside inputs. A diff that touches only
# `IpcClient.generated.ts` is either a hand-edit (which the always-run drift
# check catches) or the visible half of a Go change; in both cases "only TS
# changed" is the wrong conclusion, and running the Go suites is the cheap side
# of that bet.
go_codegen_paths() {
  {
    awk '
      /^\t.*go run \.\// { c = 1 }
      c { print; if ($0 !~ /\\$/) c = 0 }
    ' Makefile 2>/dev/null | tr ' \t' '\n\n' | sed 's/\\$//'
    git grep -I -h -oE '"[a-zA-Z0-9_][a-zA-Z0-9_./-]*\.[a-zA-Z0-9]+"' -- \
      'cmd/*gen*/*.go' '*/codegen/*.go' 2>/dev/null | tr -d '"'
  } | sed '/^$/d' | sort -u | while IFS= read -r p; do
    [ -f "$p" ] && printf '%s\n' "$p"
  done
}

GO_SCOPE_DECIDED=0
GO_SCOPE_RUN=1
GO_SCOPE_REASON=""
CHANGED_COUNT=0

# Decide once. Sets GO_SCOPE_RUN (1 run, 0 skip) and GO_SCOPE_REASON.
decide_go_scope() {
  [ "$GO_SCOPE_DECIDED" -eq 1 ] && return 0
  GO_SCOPE_DECIDED=1
  GO_SCOPE_RUN=1

  if [ "$CHANGED_SCOPE" -eq 0 ]; then
    GO_SCOPE_REASON="--changed was not given; the gate is running in full"
    return 0
  fi
  if ! git rev-parse --verify --quiet origin/main >/dev/null 2>&1; then
    GO_SCOPE_REASON="origin/main is not available, so the changed set cannot be derived — running everything"
    return 0
  fi

  local changed pkg_dirs embed_globs codegen_paths p d hit=""
  changed="$(changed_paths)"
  if [ -z "$changed" ]; then
    GO_SCOPE_REASON="the changed set came back EMPTY, which is indistinguishable from a broken derivation — running everything"
    return 0
  fi
  CHANGED_COUNT="$(printf '%s\n' "$changed" | wc -l | tr -d ' ')"

  pkg_dirs="$(go_package_dirs)"
  embed_globs="$(go_embed_globs)"
  codegen_paths="$(go_codegen_paths)"
  if [ -z "$pkg_dirs" ]; then
    GO_SCOPE_REASON="no Go package directories were derived, which cannot be right — running everything"
    return 0
  fi

  while IFS= read -r p; do
    [ -n "$p" ] || continue
    case "$p" in
      *.go|go.mod|go.sum|*/go.mod|*/go.sum) hit="$p (a Go source or module file)"; break ;;
    esac
    d="$(dirname "$p")"
    # Here-strings, not `printf | grep -q` (#2360): a reader that exits at
    # its match can SIGPIPE the writer and, under pipefail, read it as a miss.
    if grep -qxF -- "$d" <<<"$pkg_dirs"; then
      hit="$p (inside the Go package directory $d)"; break
    fi
    if grep -qxF -- "$p" <<<"$codegen_paths"; then
      hit="$p (a Go codegen input or output)"; break
    fi
    local g
    while IFS= read -r g; do
      [ -n "$g" ] || continue
      # $g is a glob on purpose: `//go:embed manifests/*.json` must match the
      # files it covers, so the pattern is deliberately unquoted here.
      # shellcheck disable=SC2254
      case "$p" in $g) hit="$p (embedded into a Go binary by //go:embed $g)"; break ;; esac
    done <<EOF
$embed_globs
EOF
    [ -n "$hit" ] && break
  done <<EOF
$changed
EOF

  if [ -n "$hit" ]; then
    GO_SCOPE_REASON="a Go input changed: $hit"
    GO_SCOPE_RUN=1
  else
    GO_SCOPE_REASON="none of the $CHANGED_COUNT changed path(s) is a Go source, module file, //go:embed target, file in a Go package directory, or Go codegen input/output"
    GO_SCOPE_RUN=0
  fi
  return 0
}

# ── The fast TypeScript typecheck (#2847) ────────────────────────────────────
#
# `--fast` typechecks each TypeScript workspace package the change touches, so a
# type error like #3312's fails the pre-gate in seconds instead of the full gate
# twenty minutes later. The packages come from the root package.json
# `workspaces`, so a new package is picked up without editing this script.
#
# A package is ELIGIBLE only when its typecheck reads tracked files and installed
# dependencies alone. One that depends on another workspace package is left out:
# a workspace dependency resolves through that package's `types`, which is build
# output a fresh worktree lacks. Today that leaves out packages/nightgauge, which
# imports @nightgauge/sdk through packages/nightgauge-sdk/dist/index.d.ts; the
# full gate typechecks it after "Build SDK types". An eligible package runs its
# own `typecheck` script when it has one, and `tsc --noEmit -p <dir>` otherwise.
#
# TOUCHED, under `--fast`, is decided over changed_paths and FAILS CLOSED like
# decide_go_scope: no origin/main or an empty derivation typechecks every
# eligible package. A root package.json, package-lock.json or tsconfig*.json
# touches every package. The full gate typechecks every eligible package.

# One line per workspace package: <dir> TAB <script|tsc|excluded> TAB <reason>.
ts_workspace_plan() {
  node -e '
const fs = require("fs"), path = require("path");
const root = JSON.parse(fs.readFileSync("package.json", "utf8"));
let globs = root.workspaces || [];
if (!Array.isArray(globs)) globs = globs.packages || [];
const dirs = [];
for (const g of globs) {
  if (g.endsWith("/*")) {
    const base = g.slice(0, -2);
    for (const e of fs.readdirSync(base).sort()) {
      const d = base + "/" + e;
      if (fs.existsSync(path.join(d, "package.json"))) dirs.push(d);
    }
  } else if (g.includes("*")) {
    throw new Error("unsupported workspaces pattern: " + g);
  } else {
    dirs.push(g);
  }
}
const pkgs = dirs.map((d) => ({ d, j: JSON.parse(fs.readFileSync(path.join(d, "package.json"), "utf8")) }));
const names = new Set(pkgs.map((p) => p.j.name));
for (const { d, j } of pkgs) {
  const deps = Object.assign({}, j.dependencies, j.devDependencies, j.peerDependencies, j.optionalDependencies);
  const ws = Object.keys(deps).filter((n) => names.has(n) && n !== j.name).sort();
  const script = Boolean(j.scripts && j.scripts.typecheck);
  if (ws.length) {
    console.log(d + "\texcluded\tdepends on workspace package " + ws.join(", ") +
      ", whose types resolve through its build output");
  } else if (!script && !fs.existsSync(path.join(d, "tsconfig.json"))) {
    console.log(d + "\texcluded\thas neither a typecheck script nor a tsconfig.json");
  } else {
    console.log(d + "\t" + (script ? "script" : "tsc") + "\t");
  }
}'
}

ts_typecheck_label() { # ts_typecheck_label <dir> <script|tsc>
  if [ "$2" = script ]; then
    printf 'TypeScript typecheck %s (npm run typecheck)\n' "$1"
  else
    printf 'TypeScript typecheck %s (tsc --noEmit -p)\n' "$1"
  fi
}

TS_CHANGED_DERIVED=0
TS_CHANGED=""
TS_CHANGED_REASON=""

# ts_package_touched <dir> — status 0 when `--fast` must typecheck <dir>.
# Sets TS_TOUCH_REASON either way.
ts_package_touched() {
  local dir="$1" p
  if [ "$TS_CHANGED_DERIVED" -eq 0 ]; then
    TS_CHANGED_DERIVED=1
    if ! git rev-parse --verify --quiet origin/main >/dev/null 2>&1; then
      TS_CHANGED_REASON="origin/main is not available, so the changed set cannot be derived"
    else
      TS_CHANGED="$(changed_paths)"
      [ -n "$TS_CHANGED" ] ||
        TS_CHANGED_REASON="the changed set came back EMPTY, which is indistinguishable from a broken derivation"
    fi
  fi
  if [ -n "$TS_CHANGED_REASON" ]; then
    TS_TOUCH_REASON="$TS_CHANGED_REASON — typechecking every eligible package"
    return 0
  fi
  while IFS= read -r p; do
    case "$p" in
      "$dir"/*)
        TS_TOUCH_REASON="$p changed"
        return 0
        ;;
      package.json|package-lock.json|tsconfig*.json)
        TS_TOUCH_REASON="$p changed, and it is an input to every package"
        return 0
        ;;
    esac
  done <<EOF
$TS_CHANGED
EOF
  TS_TOUCH_REASON="none of the changed paths is under $dir or a root package.json, package-lock.json or tsconfig*.json"
  return 1
}

if [ "$TS_SCOPE_PROBE" -eq 1 ]; then
  ts_probe_plan="$(ts_workspace_plan)" || exit 2
  while IFS="$(printf '\t')" read -r ts_dir ts_kind ts_reason; do
    [ -n "$ts_dir" ] || continue
    if [ "$ts_kind" = excluded ]; then
      echo "$ts_dir: EXCLUDED — $ts_reason"
    elif ts_package_touched "$ts_dir"; then
      echo "$ts_dir: RUN ($(ts_typecheck_label "$ts_dir" "$ts_kind")) — $TS_TOUCH_REASON"
    else
      echo "$ts_dir: SKIP — $TS_TOUCH_REASON"
    fi
  done <<EOF
$ts_probe_plan
EOF
  exit 0
fi

if [ "$SCOPE_PROBE" -eq 1 ]; then
  decide_go_scope
  scope_probe_paths="$(changed_paths)"
  if [ -n "$scope_probe_paths" ]; then
    echo "changed paths ($(printf '%s\n' "$scope_probe_paths" | wc -l | tr -d ' ')):"
    printf '%s\n' "$scope_probe_paths" | sed 's/^/  /'
  else
    echo "changed paths (0):"
  fi
  if [ "$GO_SCOPE_RUN" -eq 1 ]; then
    echo "go suites: RUN"
  else
    echo "go suites: SKIP"
  fi
  echo "reason: $GO_SCOPE_REASON"
  exit 0
fi

# --- Preflight: every path this gate consumes must EXIST (#983) --------------
#
# Every step below used to be wrapped in `if [ -f <the script it runs> ]; then`
# with no `else` and no warning. If the file was deleted, renamed or moved, the
# step vanished from the gate and `ci-local.sh` still exited 0 — a gate that
# silently stops gating, in the one place the reduction is invisible: its own
# green exit. An existence check is not a consumption check (#975); every path
# here is a TRACKED file in this repository, and an absent tracked file is an
# error, not a configuration to degrade gracefully around.
#
# So the guards are gone and the requirement is asserted ONCE, up front, by
# name. A missing path fails in under a second instead of after the full gate,
# and says which path is missing.
#
# Keep these lists in step with the `run_step` calls below. `--list-steps` plus
# scripts/ci-local-steps.txt (asserted by scripts/test-ci-local-inventory.sh)
# is what makes a drift between the two impossible to land silently.
REQUIRED_FILES=(
  go.mod
  scripts/test-ci-local-inventory.sh
  packages/nightgauge/tests/vscode-host/launch.ts
  scripts/opencode-integration.sh
  scripts/adapter-cli-pin.sh
  scripts/ci-local-steps.txt
  scripts/test-branch-merged-check.sh
  scripts/test-post-merge-check.sh
  scripts/test-publish-vsix-set.sh
  scripts/test-npm-audit-check.sh
  scripts/test-automation-trigger.sh
  scripts/test-sign-macos-binaries.sh
  scripts/test-verify-archive-binaries.sh
  scripts/verify-archive-binaries.sh
  scripts/test-verify-darwin-universal.sh
  scripts/verify-darwin-universal.sh
  scripts/test-build-darwin-notifier.sh
  scripts/build-darwin-notifier.sh
  scripts/test-check-shipped-code.sh
  packages/nightgauge/scripts/check-shipped-code.sh
  scripts/test-scrub-evidence.sh
  docker/clean-install/scrub-evidence.sh
  scripts/test-capture-cli-help.sh
  scripts/capture-cli-help.sh
  scripts/test-adapter-canary.sh
  scripts/adapter-canary.sh
  scripts/test-platform-smoke.sh
  scripts/platform-smoke.sh
  scripts/test-ci-change-class.sh
  scripts/npm-audit-check.js
  scripts/semgrep-check.sh
  scripts/semgrep-allowlist.py
  .semgrep/allowlist.yaml
  scripts/validate-skill-metadata.sh
  scripts/test-validate-skill-metadata.sh
  scripts/publication-boundary-check.py
  scripts/test-publication-boundary.sh
  scripts/test-publication-boundary-rename.py
  scripts/test-publication-boundary-ceiling.py
  scripts/test-publication-boundary-erosion.py
  scripts/test-publication-boundary-attribution.sh
  scripts/test-publication-boundary-hermeticity.sh
  scripts/check-boundary-allowlist-isolation.sh
  scripts/test-check-boundary-allowlist-isolation.sh
  scripts/publication-push-guard.sh
  scripts/install-publication-push-hook.sh
  scripts/test-publication-push-guard.sh
  .husky/pre-push
  scripts/check-band-vocabulary.py
  scripts/test-band-vocabulary-check.sh
  scripts/check-visibility-prose.py
  scripts/test-workflow-refs-check.sh
  scripts/test-marketplace-channel.sh
  scripts/test-release-channel-wiring.sh
  scripts/release-margin-builds.sh
  scripts/release-rc-margin-check.sh
  scripts/test-release-margin.sh
  scripts/check-gofmt.sh
  scripts/test-check-gofmt.sh
  scripts/verify-registry-pat.sh
  scripts/main-build-version.sh
  scripts/test-main-build-version.sh
  scripts/playwright-os-deps.sh
  scripts/test-playwright-os-deps.sh
  scripts/test-vsix-host-target.sh
  packages/nightgauge/scripts/vsix-host-target.sh
  scripts/test-verify-release-channels.sh
  scripts/verify-release-channels.sh
  scripts/check-workflow-refs.py
  scripts/check-action-pins.py
  scripts/test-check-action-pins.sh
  scripts/check-lock-satisfies-declared.mjs
  scripts/test-check-lock-satisfies-declared.sh
  scripts/validate-proposal-artifact.mjs
  scripts/apply-proposal-artifact.sh
  scripts/test-validate-proposal-artifact.sh
  scripts/pr-review.mjs
  scripts/pr-review-claude.sh
  .github/workflows/pr-review-confinement.yml
  scripts/test-pr-review.sh
  scripts/install-npm-cli.sh
  scripts/test-install-npm-cli.sh
  scripts/install-syft.sh
  scripts/test-install-syft.sh
  .github/scripts/cla-check.test.mjs
  scripts/test-measure-cache-boundary-loss.sh
  scripts/validate-phase-markers.ts
  packages/nightgauge/scripts/generate-package-contributions.ts
  packages/nightgauge/scripts/check-engine-types.mjs
  scripts/check-md-links.sh
  scripts/test-check-md-links.sh
  scripts/check-doc-script-refs.sh
  scripts/test-check-doc-script-refs.sh
  scripts/test-credential-scan-rules.sh
  scripts/test-credential-scan.sh
  scripts/credential-scan.sh
  scripts/check-decisions-index.sh
  scripts/test-check-decisions-index.sh
  scripts/check-agent-guidance.sh
  skills/smart-setup/scripts/check-agent-guidance.sh
  scripts/test-agent-guidance-check.sh
  scripts/check-changelog.sh
  scripts/test-check-changelog.sh
  scripts/check-plugin-version.sh
  scripts/test-check-plugin-version.sh
  scripts/plugin-version-bump.sh
  scripts/test-plugin-version-bump.sh
  scripts/check-plugin-install-docs.sh
  scripts/test-check-plugin-install-docs.sh
  scripts/fetch-rc-vsix.sh
  scripts/test-fetch-rc-vsix.sh
  docker/clean-install/count-bundle-skill-reads.sh
  scripts/test-count-bundle-skill-reads.sh
  docker/clean-install/bundle-skill-source.sh
  scripts/test-bundle-skill-source.sh
  scripts/lib/clean-install-bundle-rule.sh
  scripts/test-clean-install-bundle-rule.sh
  scripts/test-plugin-hooks-path.sh
  scripts/advance-stable.sh
  scripts/test-advance-stable.sh
  scripts/test-mirror-drift-gate.sh
  scripts/test-install-agent-skills-targets.sh
  scripts/test-issue-body-contract.sh
  scripts/check-issue-body-contract.py
  scripts/test-skill-echo-json.sh
  scripts/check-skill-echo-json.py
  skills/nightgauge-pr-create/tests/push-branch.test.sh
  scripts/test-pipefail-early-exit.sh
  scripts/check-pipefail-early-exit.py
  scripts/install-agent-skills.sh
  scripts/test-mirror-link-check.sh
  scripts/check-mirror-links.py
  scripts/test-mirror-includes.sh
  scripts/lib/mirror_includes.py
  scripts/check-go-test-skips.py
  scripts/go-test-skip-allowlist.txt
  scripts/go-test-json-echo.py
  scripts/lib/ci_local_failures.sh
  scripts/test-ci-local-concurrency.sh
  scripts/test-ci-local-machine-deps.sh
  scripts/lib/require-bash4.sh
  scripts/lib/ci-local-budget.sh
  scripts/test-ci-local-changed-scope.sh
  scripts/test-ci-local-bootstrap.sh
  scripts/ci-local-go-test.sh
  scripts/go-test-shard.py
  scripts/go-test-shards.txt
  scripts/test-go-test-shard.sh
  scripts/test-ci-local-go-pass-stamp.sh
  scripts/test-ci-local-gate-reuse.sh
  scripts/test-ci-local-fast-typecheck.sh
  tests/fixtures/ci-local-fast-3312/grep-for-symbol.ts.fixture
  scripts/state-backstop.sh
  scripts/test-state-backstop.sh
  scripts/doctor-app-permission-walkthrough.sh
  scripts/test-doctor-app-permission-walkthrough.sh
)

# Makefile targets the gate invokes. `[ -f Makefile ] && grep -q '^t:' Makefile`
# was the compound form of the same defect: it skipped silently on a missing
# Makefile OR a renamed target.
REQUIRED_MAKE_TARGETS=(
  generate-ipc-client
  check-terminal-kind-table
  check-platform-operations
)

# package.json scripts the gate invokes. Same shape again: `grep -q '"lint"'
# package.json` skipped the step when the script was renamed.
REQUIRED_NPM_SCRIPTS=(
  lint
  format:check
  build
  test
)

# Tools a step needs that npm ci does not provide. Absent, a step failed late
# and read as a finding about the change (#2801). Listed in docs/GIT_WORKFLOW.md.
REQUIRED_TOOLS=(git go make node npm npx jq perl python3 yq)

MISSING=()
# The probe modes run no tool-dependent step, and the reuse harness hides every
# PATH dir holding a nightgauge binary, which can hide yq and jq with it.
if [ -z "${LEDGER_PROBE:-}" ] && [ "${LIST_STEPS:-0}" != "1" ]; then
  for t in "${REQUIRED_TOOLS[@]}"; do
    command -v "$t" >/dev/null || MISSING+=("missing required tool: $t")
  done
fi
for path in "${REQUIRED_FILES[@]}"; do
  [ -e "$path" ] || MISSING+=("missing required file: $path")
done
if [ ! -f Makefile ]; then
  MISSING+=("missing required file: Makefile")
else
  for target in "${REQUIRED_MAKE_TARGETS[@]}"; do
    grep -q "^${target}:" Makefile || MISSING+=("missing required Makefile target: ${target}")
  done
fi
if [ ! -f package.json ]; then
  MISSING+=("missing required file: package.json")
else
  for script in "${REQUIRED_NPM_SCRIPTS[@]}"; do
    grep -q "\"${script}\":" package.json || MISSING+=("missing required package.json script: ${script}")
  done
fi
if [ "${#MISSING[@]}" -gt 0 ]; then
  {
    echo "✗ ci-local.sh preflight failed — this gate cannot run as written."
    printf '  - %s\n' "${MISSING[@]}"
    echo ""
    echo "Every path above is a tracked file, Makefile target or package.json"
    echo "script that a step below invokes. A missing one used to make its step"
    echo "disappear from the gate silently (#983); it is now a hard failure."
    echo "Restore the path, or delete its step AND its entry in"
    echo "scripts/ci-local-steps.txt together. A missing tool is a prerequisite:"
    echo "install it (docs/GIT_WORKFLOW.md#mandatory-local-ci-validation-never-skip)."
  } >&2
  exit 1
fi

# ── The machine-wide heavy-step budget ───────────────────────────────────────
#
# One slot directory per concurrently-running grouped step, shared by every gate
# on this machine for this repository. Keyed on `--git-common-dir`, so every
# worktree of this repository draws on one budget — they are the gates that
# actually collide — while an unrelated checkout elsewhere keeps its own.
#
# `mkdir` is the primitive on purpose: atomic on every filesystem this repo is
# cloned onto, and `flock(1)` does not exist on macOS.
MAIN_PID=$$
# The MACHINE-WIDE number of concurrent grouped steps. Before #1983 this bounded
# each process separately, so three gates ran 12 heavy jobs on 12 cores and the
# kernel started killing children. The default was then a fixed 4, sized on
# that 12-core box; on a 30-core box it idles most of the machine (#3127). It is
# now max(4, ncpu/3), capped at 12, and an explicit CI_LOCAL_JOBS still wins.
# Only the default changed: the slot algorithm is the one #1983 introduced.
# shellcheck source=lib/ci-local-budget.sh
. "$REPO_ROOT/scripts/lib/ci-local-budget.sh"
if [ -n "${CI_LOCAL_JOBS:-}" ]; then
  CI_LOCAL_JOBS_SOURCE="CI_LOCAL_JOBS env"
else
  _ncpu="$(ci_local_detect_ncpu)"
  CI_LOCAL_JOBS="$(ci_local_default_jobs "$_ncpu")"
  CI_LOCAL_JOBS_SOURCE="default max(4, ncpu/3) cap 12, ncpu=$_ncpu"
  unset _ncpu
fi
CI_LOCAL_BUDGET_LINE="Heavy-step budget: CI_LOCAL_JOBS=$CI_LOCAL_JOBS ($CI_LOCAL_JOBS_SOURCE)"
if [ "$BUDGET_PROBE" -eq 1 ]; then
  echo "$CI_LOCAL_BUDGET_LINE"
  exit 0
fi
# Seconds to wait for a slot before proceeding anyway with a warning. The budget
# is advisory — the gate's CORRECTNESS does not depend on it, only the box's
# health does — so exceeding it beats hanging.
CI_LOCAL_SLOT_WAIT="${CI_LOCAL_SLOT_WAIT:-1800}"
SLOT_ROOT=""
GROUP_SLOTS=()
# Identifies THIS gate for the life of the process, so a release can tell "my
# slot" from "a slot that has since been handed to someone else". Slot paths are
# numbered 1..CI_LOCAL_JOBS and therefore REUSED: a grouped child removes its own
# slot the moment it finishes, another gate can take that same path immediately,
# and this gate's exit-time sweep still has the path in GROUP_SLOTS. Without an
# owner stamp that sweep deletes the other gate's LIVE slot, silently shrinking
# the machine-wide budget it is the whole point of this mechanism to hold — and
# only when gates overlap, which is the only case it exists for.
GATE_ID="$$-$(date +%s)"

slot_key() {
  local common
  common="$(git rev-parse --git-common-dir 2>/dev/null || true)"
  [ -n "$common" ] || common="$REPO_ROOT"
  case "$common" in /*) ;; *) common="$REPO_ROOT/$common" ;; esac
  printf '%s' "$common" | cksum | awk '{print $1}'
}

# Is the slot's holder alive? A zombie is not: `kill -0` succeeds on one, yet it
# holds no CPU, memory or files. A grouped child SIGKILLed by the kernel stays a
# zombie until the gate's main shell reaps it, and main is blocked inside the
# `slot_acquire` command substitution that would reclaim it (#3559). If `ps`
# cannot answer, `kill -0` alone decides, so this only ever frees MORE dead
# slots, never a live one.
slot_pid_alive() { # slot_pid_alive <pid>
  local stat
  [ -n "$1" ] && kill -0 "$1" 2>/dev/null || return 1
  stat="$(ps -o stat= -p "$1" 2>/dev/null | tr -d ' ' || true)"
  case "$stat" in Z*) return 1 ;; esac
  return 0
}

# A slot whose owner is gone is not a slot. Reclaimed ONLY on a dead pid, never
# on age: #1697 was an age-based cleanup that deleted a LIVE sandbox, and the
# same mistake here would hand two gates the same slot.
slot_reclaim_dead() {
  local slot pid reclaimed=0
  for slot in "$SLOT_ROOT"/*; do
    [ -d "$slot" ] || continue
    pid=""
    [ -r "$slot/pid" ] && pid="$(cat "$slot/pid" 2>/dev/null || true)"
    if ! slot_pid_alive "$pid"; then
      rm -rf "$slot" 2>/dev/null && reclaimed=1
    fi
  done
  [ "$reclaimed" -eq 1 ]
}

slots_in_use() {
  local slot n=0
  for slot in "$SLOT_ROOT"/*; do
    [ -d "$slot" ] && n=$((n + 1))
  done
  printf '%s\n' "$n"
}

# Take one slot, blocking until the machine-wide budget allows it. Prints the
# slot's path on stdout; the caller's child owns it and removes it when done.
# One line per held slot: who holds it, whether that pid is alive, dead or a
# zombie (`kill -0` succeeds but the process is unreaped), whether it is
# this gate's MAIN pid, and for how long. A silent 30-minute wait was #3133's
# whole defect; the wait now names what it is waiting on. Best-effort: a
# diagnostic must never fail the gate.
slot_holders() {
  local slot pid owner alive ismain mtime age cmd now
  now="$(date +%s)"
  for slot in "$SLOT_ROOT"/*; do
    [ -d "$slot" ] || continue
    pid=""; owner=""
    [ -r "$slot/pid" ] && pid="$(cat "$slot/pid" 2>/dev/null || true)"
    [ -r "$slot/owner" ] && owner="$(cat "$slot/owner" 2>/dev/null || true)"
    alive=dead
    if slot_pid_alive "$pid"; then
      alive=alive
    elif [ -n "$pid" ] && kill -0 "$pid" 2>/dev/null; then
      alive=zombie
    fi
    ismain=no
    [ "$pid" = "$MAIN_PID" ] && ismain=yes
    # GNU first: on Linux `stat -f` prints filesystem info for `%m`, not mtime.
    mtime="$(stat -c %Y "$slot/owner" 2>/dev/null || stat -f %m "$slot/owner" 2>/dev/null || true)"
    age="?"
    case "$mtime" in ''|*[!0-9]*) ;; *) age="$((now - mtime))s" ;; esac
    cmd=""
    [ -n "$pid" ] && cmd="$(ps -o command= -p "$pid" 2>/dev/null | sed -n 1p | cut -c1-80 || true)"
    echo "    slot ${slot##*/}: pid=${pid:-none} $alive main=$ismain owner=${owner:-none}" \
         "age=$age cmd=${cmd:-?}" >&2
  done
  return 0
}

# One pass over slots 1..CI_LOCAL_JOBS. Takes the first free one and prints its
# path, or prints nothing and returns 1. Never sleeps.
slot_take_free() {
  local i=1
  # Re-created every pass: a root deleted under a live gate must not be
  # waited on for the whole CI_LOCAL_SLOT_WAIT.
  mkdir -p "$SLOT_ROOT" 2>/dev/null || true
  while [ "$i" -le "$CI_LOCAL_JOBS" ]; do
    if mkdir "$SLOT_ROOT/$i" 2>/dev/null; then
      # `owner` is written once and never rewritten; `pid` is rewritten by
      # `run_group` with the child's pid so a killed child's slot becomes
      # reclaimable. They answer different questions: `pid` is "is the holder
      # alive", `owner` is "is this still the same holder".
      printf '%s\n' "$GATE_ID" > "$SLOT_ROOT/$i/owner"
      printf '%s\n' "$$" > "$SLOT_ROOT/$i/pid"
      printf '%s\n' "$SLOT_ROOT/$i"
      return 0
    fi
    i=$((i + 1))
  done
  return 1
}

# Take a slot only if one is free now (#3143): one pass, then one more pass if a
# dead holder's slot was reclaimed. Prints the slot's path, or nothing when the
# budget is full. Never waits: a light grouped step that gets nothing runs inline
# in the serial chain instead of stalling it.
slot_try_acquire() {
  slot_take_free && return 0
  slot_reclaim_dead && slot_take_free && return 0
  return 0
}

# Block until a slot is free and print its path. After CI_LOCAL_SLOT_WAIT
# seconds it gives up, prints an EMPTY line and returns 0: the caller proceeds
# over the budget. `run_group --wait` reads that empty slot as the timeout
# signal (#3155), so keep the give-up branch printing nothing but a newline.
slot_acquire() {
  local waited=0 announced=0
  while : ; do
    slot_take_free && return 0
    slot_reclaim_dead && continue
    if [ "$announced" -eq 0 ]; then
      echo "  (waiting for a heavy-step slot: $(slots_in_use)/$CI_LOCAL_JOBS in use" \
           "machine-wide, shared with any other gate for this repository)" >&2
      slot_holders
      announced=1
    fi
    sleep 1
    waited=$((waited + 1))
    if [ "$waited" -ge "$CI_LOCAL_SLOT_WAIT" ]; then
      echo "  ! waited ${waited}s for a heavy-step slot and gave up waiting;" \
           "proceeding OVER the machine-wide budget of $CI_LOCAL_JOBS." >&2
      slot_holders
      printf '\n'
      return 0
    fi
    if [ $((waited % 60)) -eq 0 ]; then
      echo "  (still waiting ${waited}s for a heavy-step slot: $(slots_in_use)/$CI_LOCAL_JOBS in use)" >&2
      slot_holders
    fi
  done
}

# Release a slot ONLY if this gate still owns it. A path we no longer own is
# either already gone or now another gate's live slot; in both cases the correct
# action is nothing.
slot_release() { # slot_release <slot-dir>
  [ -n "${1:-}" ] || return 0
  [ -d "$1" ] || return 0
  local owner=""
  [ -r "$1/owner" ] && owner="$(cat "$1/owner" 2>/dev/null || true)"
  [ "$owner" = "$GATE_ID" ] || return 0
  rm -rf "$1" 2>/dev/null || true
  return 0
}

# Hand back every slot this gate still holds. Called on interrupt and at exit:
# a leaked slot would shrink the budget for the next gate until its pid file
# aged into a dead pid, and the pid would be OURS, so nothing else could reclaim
# it while we lived.
release_own_slots() {
  [ -n "${GROUP_SLOTS+x}" ] || return 0
  local slot
  for slot in ${GROUP_SLOTS[@]+"${GROUP_SLOTS[@]}"}; do
    slot_release "$slot"
  done
  GROUP_SLOTS=()
  return 0
}

# Report the neighbours rather than hide them: "why is my gate slower than the
# 7m10s in the comments" has exactly one common answer.
announce_neighbours() {
  mkdir -p "$SLOT_ROOT" 2>/dev/null || true
  slot_reclaim_dead >/dev/null 2>&1 || true
  local n
  n="$(slots_in_use)"
  if [ "$n" -gt 0 ]; then
    echo "Note: $n of $CI_LOCAL_JOBS machine-wide heavy-step slots are already in use" \
         "by another gate for this repository. Concurrent gates are supported and" \
         "share this budget (#1983); expect a longer wall clock, not a failure."
  fi
}

# ── Orphan reaping ───────────────────────────────────────────────────────────
#
# `go test` children outliving the gate that spawned them were observed
# alongside #1983. The repository rule is that a background process's PID is
# captured at spawn, killed BY PID, and verified dead — `jobs` from a later
# shell does not see them and `pkill go` is not this gate's business.
#
# Descendants are enumerated BEFORE anything is signalled: once a `go test`
# parent dies its children reparent to init and `pgrep -P` can no longer find
# them.
descendant_pids() { # descendant_pids <pid>
  local pid="$1" kid
  for kid in $(pgrep -P "$pid" 2>/dev/null || true); do
    descendant_pids "$kid"
    printf '%s\n' "$kid"
  done
}

reap_group_children() {
  # The traps are armed before the group arrays are declared, so this must
  # tolerate their absence rather than dying under `set -u`.
  [ -n "${GROUP_PIDS+x}" ] || return 0
  [ "${#GROUP_PIDS[@]}" -eq 0 ] && return 0
  local pid all="" p survivors=""
  for pid in "${GROUP_PIDS[@]}"; do
    kill -0 "$pid" 2>/dev/null || continue
    all="$all $(descendant_pids "$pid" | tr '\n' ' ') $pid"
  done
  [ -n "${all// /}" ] || return 0
  echo "  (reaping ${#GROUP_PIDS[@]} concurrent step(s) and their children)" >&2
  for p in $all; do kill -TERM "$p" 2>/dev/null || true; done
  sleep 1
  for p in $all; do
    kill -0 "$p" 2>/dev/null && kill -KILL "$p" 2>/dev/null || true
  done
  sleep 1
  for p in $all; do
    kill -0 "$p" 2>/dev/null && survivors="$survivors $p"
  done
  if [ -n "${survivors// /}" ]; then
    echo "  ! these child pids survived TERM and KILL and are still running:$survivors" >&2
  fi
  return 0
}

# ── The gate ledger (#2784) ──────────────────────────────────────────────────
#
# A pipeline run repeated this gate across stages on a tree that had not changed.
# The binary owns the ledger (no script writes under the git directory by path,
# #2700): this asks whether the exact tree already passed, skips the run if so,
# and records every run's start and finish, so a killed gate is counted too. A
# missing or older binary means a full run and one line saying so: the safe
# direction. GitHub Actions never consults the ledger, because a runner has none
# to read. Plain CI is not that test: agent stage shells export CI too, and
# keying on it left every pipeline gate unrecorded and unreused.
GATE_LEDGER_BIN=""
GATE_RUN_ID=""
GATE_TREE=""
GATE_RUN_STARTED=0
GATE_LEDGER_STEPS=0

gate_ledger_open() {
  [ -z "${GITHUB_ACTIONS:-}" ] || return 0
  # `--fast` is not a gate (#2847): it is never recorded, so never counted and
  # never reused as a pass.
  [ "$FAST_MODE" -eq 0 ] || return 0
  local bin status full_flag=""
  bin="${NIGHTGAUGE_BIN:-}"
  [ -n "$bin" ] && [ -x "$bin" ] || bin="$(command -v nightgauge 2>/dev/null || true)"
  if [ -z "$bin" ]; then
    echo "gate ledger: no nightgauge binary, so this run is neither reused nor recorded"
    return 0
  fi
  if ! status="$("$bin" ci gate-status --kind local-gate --json 2>/dev/null)" ||
    ! printf '%s' "$status" | jq -e . >/dev/null 2>&1; then
    echo "gate ledger: $bin has no ci gate-status, so this run is neither reused nor recorded"
    return 0
  fi
  GATE_LEDGER_BIN="$bin"
  # A binary older than #2847 has no --failed-step and would reject the whole
  # finish line, so the step names are passed only when its help lists them.
  local record_help
  record_help="$("$bin" ci gate-record --help 2>/dev/null || true)"
  if grep -q -- '--failed-step' <<<"$record_help"; then
    GATE_LEDGER_STEPS=1
  else
    echo "gate ledger: $bin has no gate-record --failed-step, so failing steps are not recorded"
  fi
  GATE_TREE="$(printf '%s' "$status" | jq -r '.tree // ""')"
  if [ "$CHANGED_SCOPE" -eq 0 ] && [ "$NO_REUSE" -eq 0 ] &&
    [ "$(printf '%s' "$status" | jq -r '.reusable')" = "true" ]; then
    echo "✓ Gate skipped: tree $GATE_TREE already passed" \
      "($(printf '%s' "$status" | jq -r '"\(.passed_stage // "" | if . == "" then "outside a stage" else . end) at \(.passed_at), \(.passed_seconds)s"'))."
    echo "  Force a run with: bash scripts/ci-local.sh --no-reuse"
    # A full pass included the go test step, so pre-push may skip it here too,
    # even when the pass came from another worktree of this clone.
    printf '%s\n' "$GATE_TREE" >"$LOG_DIR/go-test-pass.tree" || true
    "$bin" ci gate-record --event reused --kind local-gate --tree "$GATE_TREE" >/dev/null 2>&1 || true
    exit 0
  fi
  [ "$CHANGED_SCOPE" -eq 1 ] || full_flag="--full"
  GATE_RUN_STARTED=$SECONDS
  # shellcheck disable=SC2086 # full_flag is one flag or nothing
  # Under `ci gate-run`, record under its run id, so its supersede line and
  # this run's own finish name one run (#3207). Newer binaries also adopt it
  # from the environment; passing it explicitly covers older ones.
  local run_flag=""
  [ -z "${NIGHTGAUGE_GATE_RUN_ID:-}" ] || run_flag="--run-id $NIGHTGAUGE_GATE_RUN_ID"
  # shellcheck disable=SC2086 # full_flag and run_flag are one flag or nothing
  GATE_RUN_ID="$("$bin" ci gate-record --event start --kind local-gate --tree "$GATE_TREE" \
    $full_flag $run_flag 2>/dev/null || true)"
}

# Called from the EXIT trap, so every way out of a run records its verdict. Pass
# needs exit 0 and no failed step. Any other exit that no real check failed is an
# infrastructure stop: it asserted nothing about the tree.
gate_ledger_finish() { # gate_ledger_finish <exit code>
  [ -n "$GATE_RUN_ID" ] || return 0
  local run="$GATE_RUN_ID" verdict=infra full_flag=""
  GATE_RUN_ID=""
  if [ "$1" -eq 0 ] && [ "${FAIL_COUNT:-0}" -eq 0 ]; then
    verdict=pass
  elif [ "${FAIL_COUNT:-0}" -gt "${INFRA_COUNT:-0}" ]; then
    verdict=fail
  fi
  [ "$CHANGED_SCOPE" -eq 0 ] && [ "${SKIP_COUNT:-0}" -eq 0 ] && full_flag="--full"
  # Name each failed step by its kind (#2847), in declared order, so a retro can
  # count which check failed a first gate. An infra step asserted nothing.
  local step_flags=() i
  if [ "$GATE_LEDGER_STEPS" -eq 1 ]; then
    for i in "${!FAILED_STEPS[@]}"; do
      if [ "${FAILED_KINDS[$i]:-assert}" = "infra" ]; then
        step_flags+=(--infra-step "${FAILED_STEPS[$i]}")
      else
        step_flags+=(--failed-step "${FAILED_STEPS[$i]}")
      fi
    done
  fi
  # shellcheck disable=SC2086 # full_flag is one flag or nothing
  "$GATE_LEDGER_BIN" ci gate-record --event finish --run-id "$run" --kind local-gate \
    --tree "$GATE_TREE" --verdict "$verdict" --seconds "$((SECONDS - GATE_RUN_STARTED))" \
    $full_flag ${step_flags[@]+"${step_flags[@]}"} >/dev/null ||
    echo "gate ledger: this run's result was not recorded" >&2
}

on_exit() {
  local exit_code=$?
  # Only the main shell cleans up: a grouped step runs in a subshell that
  # inherits this trap, and letting it release the lock would hand the gate to
  # a second instance mid-run.
  [ "${BASHPID:-$$}" = "$MAIN_PID" ] || return 0
  reap_group_children
  release_own_slots
  # A run that ended before its last step still says whether it touched the
  # machine state (#2311). Its exit code is already non-zero.
  if [ "${BACKSTOP_DONE:-1}" -eq 0 ]; then
    BACKSTOP_DONE=1
    bash scripts/state-backstop.sh verify "$BACKSTOP_DIR/before" "$BACKSTOP_DIR/after" >&2 || true
  fi
  gate_ledger_finish "$exit_code"
  return 0
}

on_signal() { # on_signal <name>
  [ "${BASHPID:-$$}" = "$MAIN_PID" ] || exit 1
  echo "" >&2
  echo "✗ ci-local.sh interrupted by SIG$1 — stopping concurrent steps." >&2
  reap_group_children
  release_own_slots
  exit 130
}

# `--list-steps` arms nothing: it runs no steps, and ci-local.sh invokes it on
# itself as its own first step.
# CI_LOCAL_SLOT_ROOT exists for scripts/test-ci-local-concurrency.sh: the arms
# below assert the budget's behaviour, and pointing them at the REAL shared root
# would make them depend on whatever else is running on the box.
SLOT_ROOT="${CI_LOCAL_SLOT_ROOT:-${TMPDIR:-/tmp}/nightgauge-ci-local-slots-$(slot_key)}"
if [ "$LIST_STEPS" -eq 0 ]; then
  trap on_exit EXIT
  trap 'on_signal INT' INT
  trap 'on_signal TERM' TERM
fi
if [ "$SLOT_PROBE" -eq 1 ]; then
  # Take one slot exactly as a grouped step does, report what the budget looked
  # like at that moment, hold it, hand it back. This is how
  # scripts/test-ci-local-concurrency.sh asserts the budget is machine-wide
  # without running two 7-minute gates.
  probe_slot="$(slot_acquire)"
  GROUP_SLOTS+=("$probe_slot")
  echo "slot acquired: $probe_slot in_use: $(slots_in_use) budget: $CI_LOCAL_JOBS"
  [ "$SLOT_PROBE_HOLD" != "0" ] && sleep "$SLOT_PROBE_HOLD"
  release_own_slots
  echo "slot released"
  exit 0
fi
if [ "$RELEASE_PROBE" -eq 1 ]; then
  # Assert the release guard in one process, because the race it prevents cannot
  # be staged from outside: it needs a slot path this gate still has in
  # GROUP_SLOTS whose `owner` has since become someone else's. Take a slot, forge
  # a foreign owner onto it (what a reused path looks like after another gate
  # claimed it), then release and report whether the slot survived.
  rp_slot="$(slot_acquire)"
  GROUP_SLOTS+=("$rp_slot")
  printf '%s\n' "$rp_slot" > /dev/null
  echo "release probe: acquired $rp_slot"
  printf 'some-other-gate-9999\n' > "$rp_slot/owner"
  release_own_slots
  if [ -d "$rp_slot" ]; then
    echo "release probe: foreign slot SURVIVED"
  else
    echo "release probe: foreign slot DELETED"
  fi
  # Now the same slot, still ours, must be released normally — otherwise the
  # guard would be trivially satisfied by never releasing anything.
  rm -rf "$rp_slot" 2>/dev/null || true
  rp_own="$(slot_acquire)"
  GROUP_SLOTS=("$rp_own")
  release_own_slots
  if [ -d "$rp_own" ]; then
    echo "release probe: own slot LEAKED"
  else
    echo "release probe: own slot released"
  fi
  rm -rf "$rp_own" 2>/dev/null || true
  exit 0
fi
if [ "$LIST_STEPS" -eq 0 ]; then
  echo "$CI_LOCAL_BUDGET_LINE"
  announce_neighbours
fi

FAIL_COUNT=0
# Per-step wall clock, parallel arrays (#1217).
STEP_SECONDS=()
STEP_LABELS=()
# Parallel to STEP_SECONDS: "serial", "concurrent" or "skipped" (#3143). The
# serial steps run one after another, so their sum is the gate's critical path;
# the concurrent ones overlap it and are not added.
STEP_MODES=()
# Seconds the serial chain spent blocked, outside any step (#3143). A
# `run_group --wait` step blocks the chain until a slot frees, and the drain
# blocks it until the last grouped step ends. Neither is a step, so neither
# appears in the serial sum; without these the gap between that sum and the
# wall clock had no name.
SLOT_WAIT_SECONDS=0
DRAIN_WAIT_SECONDS=0
# Grouped steps whose blocking slot wait timed out and ran OVER the budget
# (#3155), with the seconds each waited. `slot_acquire` runs in `$(...)` and
# cannot set these, so `run_group` records them from the empty slot it gets.
SLOT_TIMEOUT_STEPS=()
SLOT_TIMEOUT_WAITS=()
GATE_STARTED=$SECONDS
FAILED_STEPS=()
FAILED_LOGS=()
# Parallel to FAILED_STEPS: "assert" (a check ran and said no) or "infra" (the
# harness could not run the check — a git lock, no temp space, a child killed
# under load). #1983: those are different diagnoses and the summary used to
# print both as "exit 1". An infra failure says NOTHING about the diff, and
# reporting it as a check failure is how a red gate gets dismissed as flaky.
FAILED_KINDS=()
INFRA_COUNT=0
# SKIPPED is a THIRD state, alongside passed and failed, in the same spirit as
# #1983's INFRASTRUCTURE ERROR: "this check did not run" is a different fact from
# "this check said yes", and collapsing the two is how a gate reports green over
# something it never looked at. A skipped step is never counted as a pass, never
# silently omitted, and is named with its reason in the summary of every run that
# has one (#1985).
SKIPPED_STEPS=()
SKIPPED_REASONS=()
SKIP_COUNT=0

# Every step's output is captured as well as streamed. Without this a failure
# that does not reproduce is unidentifiable after the fact: the run scrolls
# past, `npm` only logs its own exit code (never the test runner's stdout), and
# a caller that pipes to `tail` discards the very lines naming the failing
# test. Recovering "which test failed" must never depend on having guessed the
# right pipeline beforehand.
LOG_DIR="${CI_LOCAL_LOG_DIR:-$REPO_ROOT/.ci-local-logs}"
if [ "$LIST_STEPS" -eq 0 ] && [ "$SLOT_PROBE" -eq 0 ] && [ "$RELEASE_PROBE" -eq 0 ]; then
  mkdir -p "$LOG_DIR"
  rm -f "$LOG_DIR"/*.log 2>/dev/null || true
  # A failed host smoke window copies its VS Code logs beside its step log
  # (#2747); a previous run's copy would read as this run's.
  rm -rf "$LOG_DIR"/*.vscode-logs 2>/dev/null || true
fi

# `strip_ansi`, `failure_markers` and `classify_failure` live in a sourced lib
# so scripts/test-ci-local-concurrency.sh can assert them without running the
# whole gate — the reason the ANSI defect they fix survived (#1983).
# shellcheck source=scripts/lib/ci_local_failures.sh
. "$REPO_ROOT/scripts/lib/ci_local_failures.sh"

# The exit code a child never got to write. Used for the case where a grouped
# step's exit code is missing entirely.
CI_LOCAL_INFRA_EXIT=2

record_failure() { # record_failure <label> <log> <kind>
  FAIL_COUNT=$((FAIL_COUNT + 1))
  FAILED_STEPS+=("$1")
  FAILED_LOGS+=("$2")
  FAILED_KINDS+=("$3")
  [ "$3" = "infra" ] && INFRA_COUNT=$((INFRA_COUNT + 1))
  return 0
}

# skip_step <label> <reason> — record a step as NOT RUN.
#
# It still prints its label under `--list-steps`, so the step-inventory guard
# (#983) sees the same inventory whether or not the run was scoped. That is the
# point: #983 exists because a step that VANISHES is invisible in a green exit,
# and a scoped gate must not reintroduce that by another door. A step may be
# skipped, loudly, by name; a step may never disappear.
skip_step() { # skip_step <label> <reason>
  # `--fast` runs only marked steps, and no skipped step is marked, so a skip
  # there is neither listed nor reported: the subset never ran it.
  [ "$FAST_MODE" -eq 1 ] && return 0
  if [ "$LIST_STEPS" -eq 1 ]; then
    printf '%s\n' "$1"
    return 0
  fi
  echo ""
  echo "⊘ $1"
  echo "  SKIPPED — $2"
  echo "  NOT RUN, and therefore NOT PASSED. CI will run it on the pull request."
  SKIPPED_STEPS+=("$1")
  SKIPPED_REASONS+=("$2")
  SKIP_COUNT=$((SKIP_COUNT + 1))
  STEP_SECONDS+=("0")
  STEP_LABELS+=("$1 [SKIPPED]")
  STEP_MODES+=("skipped")
  return 0
}

# The skipped block prints on PASS and on FAIL, before either verdict, and is
# never folded into a count of passes (#1985).
print_skip_summary() {
  [ "$SKIP_COUNT" -eq 0 ] && return 0
  local i
  echo ""
  echo "⊘ $SKIP_COUNT step(s) were SKIPPED by --changed. They did NOT run, so they"
  echo "  asserted NOTHING about your diff — they are not passes:"
  for i in "${!SKIPPED_STEPS[@]}"; do
    echo "  ⊘ ${SKIPPED_STEPS[$i]}"
    echo "      because: ${SKIPPED_REASONS[$i]}"
  done
  echo ""
  echo "  This was a PARTIAL gate. The complete gate is \`bash scripts/ci-local.sh\`"
  echo "  with no flags, which is what the repository rule means by \"run the"
  echo "  complete local gate once before every push\". PR CI runs every step"
  echo "  above regardless, so a miss here costs a CI round trip, not a bad merge."
  return 0
}

# A slot-wait timeout means a step ran OVER the CI_LOCAL_JOBS budget (#3155).
# Printed on PASS and on FAIL, before either verdict, like the skip block: a
# run that only passed because it oversubscribed the box is not an unqualified
# pass. Prints nothing when no wait timed out.
print_slot_timeouts() {
  [ "${#SLOT_TIMEOUT_STEPS[@]}" -eq 0 ] && return 0
  local i
  echo ""
  echo "! ${#SLOT_TIMEOUT_STEPS[@]} step(s) gave up waiting for a heavy-step slot and ran OVER the budget:"
  for i in "${!SLOT_TIMEOUT_STEPS[@]}"; do
    echo "  ! ${SLOT_TIMEOUT_STEPS[$i]}  [INFRASTRUCTURE — slot wait timed out after ${SLOT_TIMEOUT_WAITS[$i]}s; ran OVER the CI_LOCAL_JOBS=$CI_LOCAL_JOBS budget]"
  done
  return 0
}

# The final verdict, factored out so `--summary-probe` drives the REAL thing
# rather than a copy that could drift from it (#1985). Returns the exit code.
print_final_verdict() {
  local i matches timeouts=${#SLOT_TIMEOUT_STEPS[@]}
  print_slot_timeouts
  if [ "$FAIL_COUNT" -eq 0 ]; then
    if [ "$SKIP_COUNT" -gt 0 ]; then
      echo ""
      echo "✓ Every CI-parity check that RAN passed — but $SKIP_COUNT was/were SKIPPED (above)."
      echo "  This is NOT \"all checks passed\"."
    fi
    if [ "$timeouts" -gt 0 ]; then
      echo ""
      echo "✓ Every CI-parity check that RAN passed — but $timeouts step(s) ran OVER the CI_LOCAL_JOBS=$CI_LOCAL_JOBS budget after a slot-wait timeout (above)."
      echo "  This is NOT an unqualified pass."
    fi
    if [ "$SKIP_COUNT" -eq 0 ] && [ "$timeouts" -eq 0 ]; then
      echo "✓ All CI-parity checks passed."
    fi
    return 0
  else
    if [ "$INFRA_COUNT" -gt 0 ]; then
      echo "✗ $FAIL_COUNT check(s) failed — $INFRA_COUNT of them INFRASTRUCTURE errors:"
    else
      echo "✗ $FAIL_COUNT check(s) failed:"
    fi
    for i in "${!FAILED_STEPS[@]}"; do
      if [ "${FAILED_KINDS[$i]}" = "infra" ]; then
        echo "  ! ${FAILED_STEPS[$i]}  [INFRASTRUCTURE — the check could not run]"
      else
        echo "  - ${FAILED_STEPS[$i]}"
      fi
      echo "      full output: ${FAILED_LOGS[$i]}"
      # Pull the failing assertions up to the summary. A vitest failure can sit
      # thousands of lines above the exit line, so "scroll up" is not a usable
      # instruction — and is exactly how a failure escapes identification.
      #
      # ANSI is stripped first: colour-printing suites put an escape sequence
      # between the indent and the ✗, so this grep matched none of them (#1983).
      matches="$(failure_markers "${FAILED_LOGS[$i]}" 15 || true)"
      if [ -n "$matches" ]; then
        printf '%s\n' "$matches" | sed 's/^/      /'
      else
        # NEVER SAY ONLY "SEE THE LOG ABOVE" (#1983). A non-zero exit with no
        # recognised marker is the case an operator cannot act on, so print the
        # tail of the log here rather than describing the absence of a message.
        echo "      no failure marker matched — last 20 lines of the log:"
        strip_ansi "${FAILED_LOGS[$i]}" | tail -20 | sed 's/^/      | /'
      fi
    done
    if [ "$INFRA_COUNT" -gt 0 ]; then
      echo ""
      echo "The ! step(s) above are INFRASTRUCTURE errors: the check could not run, so"
      echo "it asserted nothing about your diff either way. The usual cause is another"
      echo "gate or build running at the same time — see \"Concurrency\" at the top of"
      echo "this script. Re-run the gate on an idle machine before reading these as"
      echo "failures of your change, and never as \"flaky\": an unexplained red is a"
      echo "bug in this gate and wants an issue."
    fi
    if [ "$FAIL_COUNT" -gt "$INFRA_COUNT" ]; then
      echo ""
      echo "Fix the failures before pushing. Most format/lint failures are auto-fixable:"
      echo "  npm run format"
      echo "  npm run lint -- --fix"
    fi
    return 1
  fi
}

# Slowest steps + total (#1217). Printed on pass AND fail: the run you most
# want to profile is often the one that failed at minute twelve.
#
# The summed serial time sits beside the wall clock (#3143). The serial steps
# run one after another, so their sum is the floor under the wall clock however
# many cores the box has; when it is close to the wall clock, the serial chain,
# not the longest grouped step, is what to shorten next. The slot and drain
# waits above it are the rest of the gap: time the chain sat blocked on the
# budget or on the last grouped step.
print_timing_summary() {
  local total=$((SECONDS - GATE_STARTED))
  local i serial_sum=0 serial_n=0 concurrent_n=0
  for i in "${!STEP_MODES[@]}"; do
    case "${STEP_MODES[$i]}" in
      serial) serial_sum=$((serial_sum + STEP_SECONDS[i])); serial_n=$((serial_n + 1)) ;;
      concurrent) concurrent_n=$((concurrent_n + 1)) ;;
    esac
  done
  echo ""
  echo "Slot waits: ${SLOT_WAIT_SECONDS}s blocking the serial chain;" \
    "drain wait: ${DRAIN_WAIT_SECONDS}s."
  echo "Serial steps: ${serial_sum}s summed over $serial_n step(s), the critical path;" \
    "$concurrent_n concurrent step(s) ran beside them."
  echo "Wall clock: $((total / 60))m$((total % 60))s total. Slowest steps:"
  for i in "${!STEP_LABELS[@]}"; do
    printf '%6s  %s\n' "${STEP_SECONDS[$i]}s" "${STEP_LABELS[$i]}"
  done | sort -rn | sed -n '1,8s/^/  /p'
}

# run_step [--fast] <label> <command...>
#
# `--fast` marks a cheap static step that needs no build output and reads only
# tracked files (#2847). `ci-local.sh --fast` runs only marked steps, and
# `--list-steps --fast` lists them, so the subset lives on the calls themselves.
run_step() {
  local fast=0
  if [ "${1:-}" = "--fast" ]; then
    fast=1
    shift
  fi
  if [ "$FAST_MODE" -eq 1 ] && [ "$fast" -eq 0 ]; then
    return 0
  fi
  local label="$1"
  shift
  # `--list-steps` prints the inventory the gate WILL run, in execution order,
  # and runs nothing. scripts/test-ci-local-inventory.sh diffs it against the
  # checked-in scripts/ci-local-steps.txt, so a deleted or reworded step goes
  # red — an assertion against the list the script actually runs, which a
  # substring grep for `run_step` structurally cannot make.
  if [ "$LIST_STEPS" -eq 1 ]; then
    printf '%s\n' "$label"
    return 0
  fi
  local slug log code started elapsed
  slug="$(printf '%s' "$label" | tr -c '[:alnum:]' '-' | tr -s '-' | sed 's/^-//; s/-$//')"
  log="$LOG_DIR/${slug}.log"
  echo ""
  echo "▶ $label"
  echo "  \$ $*"
  started=$SECONDS
  # `tee` keeps the terminal output live; PIPESTATUS[0] preserves the command's
  # own exit code, which a bare pipeline would otherwise replace with tee's.
  # CI_LOCAL_STEP_LOG tells a step where its log lives, so it can keep
  # artefacts beside it: the host smoke tier copies a failed window's VS Code
  # logs to `<step>.vscode-logs/` (#2747).
  CI_LOCAL_STEP_LOG="$log" "$@" 2>&1 | tee "$log"
  code=${PIPESTATUS[0]}
  elapsed=$((SECONDS - started))
  # Per-step wall clock (#1217). Without it "the gate is slow" is unactionable:
  # 47 sequential steps and no way to tell which three of them are the cost.
  STEP_SECONDS+=("$elapsed")
  STEP_LABELS+=("$label")
  STEP_MODES+=("serial")
  if [ "$code" -eq 0 ]; then
    echo "  ✓ $label (${elapsed}s)"
  else
    local kind
    kind="$(classify_failure "$log" "$code")"
    if [ "$kind" = "infra" ]; then
      echo "  ! $label (INFRASTRUCTURE ERROR, exit $code, ${elapsed}s)"
    else
      echo "  ✗ $label (exit $code, ${elapsed}s)"
    fi
    record_failure "$label" "$log" "$kind"
  fi
}

# ── Parallel group runner (#1217) ───────────────────────────────────────────
#
# The gate was 836s of steps in 836s of wall clock — purely serial, at 189% CPU
# on a machine with far more cores. The fix is not "run everything with &": most
# steps here are ordered on purpose. `make generate-ipc-client` REWRITES a
# tracked file that a later step checks for drift; `npm run build` writes the
# dist/ that the test steps import; the mirror regeneration rewrites files the
# mirror gate then diffs; the publication-boundary scan reads the whole tracked
# tree and must not race a writer. Parallelising any of those produces exactly
# the order-dependent flake this gate exists to prevent — and some of those
# failures would be FALSE GREEN, which is worse than slow.
#
# So only steps that are provably read-only w.r.t. the working tree join a
# group. Each one either shells into a `mktemp -d` sandbox seeded from
# `git archive HEAD` (every regression suite here does) or only reads. The
# membership rule is written at the group's declaration site, not here — a
# reader must be able to see WHY a given step is safe to run concurrently.
#
# Failure handling is the load-bearing part. `run_step` accumulates failures in
# shell arrays, and a backgrounded step runs in a SUBSHELL whose array writes
# are discarded on exit — so a naive port loses failures silently and the gate
# reports green over a red step. Exit codes therefore travel through FILES, and
# the parent re-reads them after `wait`. `run_group_wait` is what appends to
# FAILED_STEPS, in the parent shell, in declared order.
GROUP_LABELS=()
GROUP_PIDS=()
GROUP_CODEFILES=()
GROUP_LOGS=()
GROUP_STARTS=()


# CI_LOCAL_JOBS is declared with the slot budget above, because since #1983 it
# bounds the MACHINE rather than this process.

# Escape hatch: CI_LOCAL_SERIAL=1 runs every grouped step inline, in declared
# order, exactly as before. For bisecting a failure whose interleaving matters,
# and as the answer to "is this new runner lying to me?".
CI_LOCAL_SERIAL="${CI_LOCAL_SERIAL:-0}"

# run_group [--wait] <label> <command...>
#
# `--wait` marks a long suite: with the budget full it blocks the serial chain
# until a slot frees, because run inline it would pin the chain for minutes.
# Every other grouped step takes a slot only if one is free NOW, and otherwise
# runs inline through `run_step` (#3143). The blocking form stalled the whole
# chain, serial steps included, for every light step issued while the budget
# was full, and counted that time nowhere: #3148's gate summed 401s of serial
# steps in a 792s wall clock. Inline, the chain does the step's work in the time
# it would have spent sleeping, so the machine-wide load is unchanged (the
# budget plus the one serial chain), and an inline step is serial, so it cannot
# race the steps after it. Its failure is reported exactly as a serial step's.
run_group() {
  # `--wait` and `--fast` (see run_step) lead the call, in either order.
  local wait_for_slot=0 fast_marker=()
  while :; do
    case "${1:-}" in
      --wait) wait_for_slot=1; shift ;;
      --fast) fast_marker=(--fast); shift ;;
      *) break ;;
    esac
  done
  if [ "$FAST_MODE" -eq 1 ]; then
    # The fast subset is a few seconds of static checks: run a marked step
    # serially, through run_step, and nothing else.
    [ "${#fast_marker[@]}" -eq 1 ] && run_step --fast "$@"
    return 0
  fi
  local label="$1"
  shift
  if [ "$LIST_STEPS" -eq 1 ]; then
    printf '%s\n' "$label"
    return 0
  fi
  if [ "$CI_LOCAL_SERIAL" = "1" ]; then
    run_step "$label" "$@"
    return 0
  fi

  # Throttle against the MACHINE-WIDE budget, not this shell's job table
  # (#1983). `jobs -rp` counts only our own children, so three gates each
  # admitted four heavy steps and the box ran twelve — three `go test ./...`,
  # three `-race` passes and three vitest runs on 12 cores, at load 58, where
  # children were killed before they could record an exit code.
  local slot wait_from waited timeout_marker=""
  if [ "$wait_for_slot" -eq 1 ]; then
    wait_from=$SECONDS
    slot="$(slot_acquire)"
    waited=$((SECONDS - wait_from))
    SLOT_WAIT_SECONDS=$((SLOT_WAIT_SECONDS + waited))
    # A BLOCKING acquire returns an empty slot only when it gave up (#3155).
    if [ -z "$slot" ]; then
      timeout_marker="INFRASTRUCTURE error: heavy-step slot wait timed out after ${waited}s (CI_LOCAL_SLOT_WAIT=$CI_LOCAL_SLOT_WAIT); this step ran OVER the machine-wide budget of CI_LOCAL_JOBS=$CI_LOCAL_JOBS"
      SLOT_TIMEOUT_STEPS+=("$label")
      SLOT_TIMEOUT_WAITS+=("$waited")
    fi
  else
    slot="$(slot_try_acquire)"
    if [ -z "$slot" ]; then
      echo ""
      echo "  (no free heavy-step slot for \"$label\": $CI_LOCAL_JOBS/$CI_LOCAL_JOBS in use" \
           "machine-wide; ran inline in the serial chain)"
      run_step "$label" "$@"
      return 0
    fi
  fi
  GROUP_SLOTS+=("$slot")

  local slug log codefile
  slug="$(printf '%s' "$label" | tr -c '[:alnum:]' '-' | tr -s '-' | sed 's/^-//; s/-$//')"
  log="$LOG_DIR/${slug}.log"
  codefile="$LOG_DIR/${slug}.exitcode"
  rm -f "$codefile"
  echo "▶ $label (started, concurrent)"
  # The exit code goes to a FILE, not a variable: this subshell's variables die
  # with it. `$!` is captured immediately so the parent can wait on this exact
  # child rather than on `jobs`, whose table does not survive into the parent's
  # later commands.
  # The child records its OWN duration next to its own exit code. Measuring it
  # in the parent after `wait` timed queue-to-group-end, so every grouped step
  # reported the group's total and the summary was useless for finding the
  # expensive one.
  # The child OWNS its slot: the pid file names the child, so if it is killed
  # the slot becomes reclaimable by any gate, and the child removes the slot
  # when it finishes so the budget frees up without waiting for `run_group_wait`.
  # The PARENT names the child, writing `$!` right after the fork (below). The
  # child used to rewrite the pid itself as its first statement, and a child
  # killed before that statement left the slot stamped with the live MAIN pid,
  # which `slot_reclaim_dead` never frees: the next `run_group` waited the full
  # CI_LOCAL_SLOT_WAIT in silence (#3133). The parent's write runs whether or
  # not the child is still alive, so no kill timing leaves a live non-holder.
  ( local_start=$SECONDS
    # The timeout marker leads the log so `classify_failure` reads a failure of
    # an over-budget step as infrastructure (#3155); `>` still truncates per run.
    if [ -n "$timeout_marker" ]; then
      printf '%s\n' "$timeout_marker" > "$log"
    else
      : > "$log"
    fi
    "$@" >> "$log" 2>&1
    printf '%s\n' "$?" > "$codefile"
    printf '%s\n' "$((SECONDS - local_start))" > "$codefile.secs"
    [ -n "$slot" ] && slot_release "$slot"
    true ) &
  # Stamp only a slot this gate still owns: a fast child may already have released it, and
  # the path may now be another gate's live slot.
  if [ -n "$slot" ] && [ -d "$slot" ] &&
     [ "$(cat "$slot/owner" 2>/dev/null || true)" = "$GATE_ID" ]; then
    printf '%s\n' "$!" > "$slot/pid" 2>/dev/null || true
  fi
  LAST_GROUP_SLOT="$slot"
  GROUP_PIDS+=("$!")
  GROUP_LABELS+=("$label")
  GROUP_CODEFILES+=("$codefile")
  GROUP_LOGS+=("$log")
  GROUP_STARTS+=("$SECONDS")
}

# Wait for every started group step, then fold the results into the same
# FAIL_COUNT / FAILED_STEPS the serial path uses, in DECLARED order so output is
# reproducible regardless of which step happened to finish first.
run_group_wait() {
  [ "$LIST_STEPS" -eq 1 ] && return 0
  [ "${#GROUP_PIDS[@]}" -eq 0 ] && return 0

  local i pid code elapsed drain_from=$SECONDS
  for pid in "${GROUP_PIDS[@]}"; do
    wait "$pid" 2>/dev/null || true
  done
  DRAIN_WAIT_SECONDS=$((DRAIN_WAIT_SECONDS + SECONDS - drain_from))

  for i in "${!GROUP_LABELS[@]}"; do
    if [ -r "${GROUP_CODEFILES[$i]}.secs" ]; then
      elapsed="$(cat "${GROUP_CODEFILES[$i]}.secs" 2>/dev/null || echo 0)"
    else
      elapsed=$((SECONDS - GROUP_STARTS[i]))
    fi
    # A missing exit-code file means the child died without writing one (killed,
    # disk full, a `set -e` in an unexpected place). Treat it as FAILURE, never
    # as success: an unobservable step is the false-green case this whole
    # mechanism exists to avoid.
    local unrecorded=0
    if [ -r "${GROUP_CODEFILES[$i]}" ]; then
      code="$(cat "${GROUP_CODEFILES[$i]}" 2>/dev/null || echo 1)"
    else
      # THE CASE THAT COST A DIAGNOSTIC CYCLE (#1983). A child killed under
      # concurrent load — OOM, an exhausted process table — never writes its
      # exit code, and this branch synthesised `exit 1`. Downstream that is
      # indistinguishable from a suite that asserted false, so the operator
      # reads a red required-looking gate whose log is nothing but passes.
      # It is an INFRASTRUCTURE failure and now says so by name.
      code="$CI_LOCAL_INFRA_EXIT"
      unrecorded=1
    fi
    [ -n "$code" ] || code=1

    cat "${GROUP_LOGS[$i]}" 2>/dev/null || true
    STEP_SECONDS+=("$elapsed")
    STEP_LABELS+=("${GROUP_LABELS[$i]}")
    STEP_MODES+=("concurrent")
    if [ "$code" -eq 0 ] 2>/dev/null; then
      echo "  ✓ ${GROUP_LABELS[$i]} (${elapsed}s, concurrent)"
    else
      local kind
      if [ "$unrecorded" -eq 1 ]; then
        kind=infra
        echo "  ! ${GROUP_LABELS[$i]} (INFRASTRUCTURE ERROR, ${elapsed}s, concurrent):"
        echo "      its child died without recording an exit code — killed, out of"
        echo "      memory, or out of process slots. The step did not report a result,"
        echo "      so NOTHING has been asserted about your diff. Re-run the gate."
      else
        kind="$(classify_failure "${GROUP_LOGS[$i]}" "$code")"
        if [ "$kind" = "infra" ]; then
          echo "  ! ${GROUP_LABELS[$i]} (INFRASTRUCTURE ERROR, exit $code, ${elapsed}s, concurrent)"
        else
          echo "  ✗ ${GROUP_LABELS[$i]} (exit $code, ${elapsed}s, concurrent)"
        fi
      fi
      record_failure "${GROUP_LABELS[$i]}" "${GROUP_LOGS[$i]}" "$kind"
    fi
  done

  # Every child has exited, so every slot it owned is gone. Drop our record of
  # them so `release_own_slots` cannot delete a slot a LATER child now owns.
  release_own_slots
  GROUP_LABELS=(); GROUP_PIDS=(); GROUP_CODEFILES=(); GROUP_LOGS=(); GROUP_STARTS=()
}

if [ "$GROUP_PROBE" -gt 0 ]; then
  OBS="$LOG_DIR/group-probe.observations"
  : > "$OBS"
  i=1
  while [ "$i" -le "$GROUP_PROBE" ]; do
    # Each child records how many slots were held the moment it began, so the
    # maximum below is observed from inside the budget rather than inferred.
    # `--wait`: this probe is the regression test for the BLOCKING acquisition.
    run_group --wait "group probe $i" \
      env SLOT_ROOT="$SLOT_ROOT" OBS="$OBS" HOLD="$GROUP_PROBE_HOLD" \
      sh -c 'ls -d "$SLOT_ROOT"/*/ 2>/dev/null | wc -l | tr -d " " >> "$OBS"; sleep "$HOLD"'
    # Read in the parent straight after the fork, before the child can run: the
    # slot must already name the child, not this gate's MAIN pid (#3133).
    if [ -n "${LAST_GROUP_SLOT:-}" ]; then
      gp_pid="$(cat "$LAST_GROUP_SLOT/pid" 2>/dev/null || true)"
      if [ "$gp_pid" = "${GROUP_PIDS[$((${#GROUP_PIDS[@]} - 1))]}" ]; then
        echo "group probe: slot pid is child"
      elif [ "$gp_pid" = "$MAIN_PID" ]; then
        echo "group probe: slot pid is main"
      else
        echo "group probe: slot pid is other (${gp_pid:-none})"
      fi
    fi
    # Kill the first child before the rest are spawned: its slot must be
    # reclaimed as soon as it is dead, not outlasted for CI_LOCAL_SLOT_WAIT.
    if [ "$i" -eq 1 ] && [ "${CI_LOCAL_PROBE_KILL_FIRST:-0}" = "1" ]; then
      kill -KILL "${GROUP_PIDS[0]}" 2>/dev/null || true
    fi
    i=$((i + 1))
  done
  # Reproduce the failure this issue is about: a grouped child killed before it
  # can write its exit code. `kill -KILL` on the SUBSHELL, by the pid captured at
  # spawn, is exactly what the kernel did under load 58.
  if [ "${CI_LOCAL_PROBE_KILL_CHILD:-0}" = "1" ] && [ "${#GROUP_PIDS[@]}" -gt 0 ]; then
    # The LAST child spawned: the earlier ones may already have finished while a
    # later one queued for a slot, and killing a finished child proves nothing.
    kill -KILL "${GROUP_PIDS[$((${#GROUP_PIDS[@]} - 1))]}" 2>/dev/null || true
  fi
  run_group_wait
  echo "group probe: max concurrent slots $(sort -n "$OBS" | tail -1) budget $CI_LOCAL_JOBS"
  echo "group probe: fail=$FAIL_COUNT infra=$INFRA_COUNT"
  exit 0
fi

if [ "$TIMING_PROBE" -eq 1 ]; then
  run_step "timing probe serial step" true
  if [ "$TIMING_PROBE_FAIL" -eq 1 ]; then
    run_group "timing probe concurrent step" sh -c 'sleep 3; exit 1'
  else
    run_group "timing probe concurrent step" sleep 3
  fi
  run_group_wait
  print_timing_summary
  print_final_verdict
  exit $?
fi

if [ "$FALLBACK_PROBE" -eq 1 ]; then
  run_group --wait "fallback probe long step" sleep 3
  if [ "$FALLBACK_PROBE_FAIL" -eq 1 ]; then
    run_group "fallback probe light step" false
  else
    run_group "fallback probe light step" true
  fi
  run_group --wait "fallback probe queued step" true
  run_group_wait
  print_timing_summary
  print_final_verdict
  exit $?
fi

if [ "$SUMMARY_PROBE" -eq 1 ]; then
  # One step that really passes and one that is really skipped, through the real
  # `run_step` / `skip_step` / `print_skip_summary` / `print_final_verdict` path.
  # The property under test is that the verdict of a run containing a skip is NOT
  # "All CI-parity checks passed." — the whole defence against a scoped gate
  # reporting green over a step it never looked at.
  run_step "summary probe passing step" true
  skip_step "summary probe skipped step" "the probe asked for one, to exercise this path"
  if [ "$SUMMARY_PROBE_FAIL" -eq 1 ]; then
    run_step "summary probe failing step" false
  fi
  print_skip_summary
  print_final_verdict
  exit $?
fi

if [ -n "$LEDGER_PROBE" ]; then
  # A probe runs one trivial step, so against a real binary it would record a
  # full pass for this tree and the next real gate would skip. Harness only.
  if [ -z "${NIGHTGAUGE_BIN+set}" ]; then
    echo "--ledger-probe needs NIGHTGAUGE_BIN set (a stub, or empty): it would record a false pass" >&2
    exit 2
  fi
  gate_ledger_open
  # Marked --fast so `--ledger-probe pass --fast` runs a step through the fast
  # path and can show that path records nothing (#2847).
  run_step --fast "ledger probe passing step" true
  case "$LEDGER_PROBE" in
    fail) run_step "ledger probe failing step" false ;;
    skip) skip_step "ledger probe skipped step" "the probe asked for one" ;;
  esac
  print_final_verdict
  exit $?
fi

if [ "$LIST_STEPS" -eq 0 ]; then
  gate_ledger_open
  if [ "$FAST_MODE" -eq 1 ]; then
    echo "Fast static subset (--fast, #2847): not a gate, so not recorded and never reused"
  else
    echo "CI-parity local validation — order mirrors .github/workflows/ci.yml"
  fi
  # Install dependencies once, before any step, when they are missing or stale
  # (#2562). A failed install means no npm step can run, so it is an
  # INFRASTRUCTURE stop, not a red step attributed to the change.
  DEPS_REASON="$(deps_bootstrap_reason "$REPO_ROOT")"
  if [ -n "$DEPS_REASON" ]; then
    echo "→ dependency bootstrap: $DEPS_REASON — running npm ci"
    if ! (cd "$REPO_ROOT" && npm ci --no-audit --no-fund); then
      echo "! dependency bootstrap failed [INFRASTRUCTURE — the checks could not run]" >&2
      echo "  npm ci exited non-zero; fix the install and re-run the gate." >&2
      exit 2
    fi
  fi
fi

# ── The machine-state backstop (#2311) ───────────────────────────────────────
#
# A gate run once moved a developer's legacy ~/.nightgauge data into a test's
# temporary STATE, and test cleanup deleted it: a test overrode STATE, left
# HOME real, and a CLI it spawned ran the one-time migration. The product guard
# and the hermeticity lint fix that; this makes the next leak loud. Both roots
# are recorded now and compared by the LAST step, and an interrupted run
# compares them on exit. It records only: it never restores or deletes.
BACKSTOP_DIR="$LOG_DIR/state-backstop"
BACKSTOP_DONE=1
if [ "$LIST_STEPS" -eq 0 ] && [ "$FAST_MODE" -eq 0 ]; then
  rm -rf "$BACKSTOP_DIR"
  if bash scripts/state-backstop.sh snapshot "$BACKSTOP_DIR/before"; then
    BACKSTOP_DONE=0
  else
    echo "✗ could not record ~/.nightgauge before the run (scripts/state-backstop.sh)" >&2
    exit 1
  fi
fi

# 0. Step-inventory guard (#983) — FIRST, because it is the only check that can
#    tell whether the rest of this file is still the gate it claims to be. The
#    steps below used to be guarded by `if [ -f <script> ]` with no `else`, so a
#    deleted script removed its step and this file still exited 0. It cannot
#    detect that itself: a skipped step and a passing step are identical in its
#    output and in its exit code. This diffs `--list-steps` against the
#    checked-in scripts/ci-local-steps.txt, which is a second observer.
run_step "ci-local.sh step inventory" bash scripts/test-ci-local-inventory.sh

# 0b. The gate's own concurrency and failure-reporting contract (#1983). Second,
#     because everything after it is read through the reporting helpers this
#     asserts: an ANSI-blind marker grep made every coloured failure in every
#     suite here summarise as "(no recognised failure marker)", and a grouped
#     child killed under load was reported as a plain `exit 1`, i.e. as if a
#     check had asserted false. It also pins the single-instance lock, which is
#     the general answer to a property reported three times (#1607, #1697,
#     #1983). "Second" is about trust, not data: its result is read at the
#     drain with every other grouped step, and a red one is named in the final
#     summary like any other. Grouped since #3143 (~140s): it writes only its
#     own `mktemp -d` (logs, slot roots, fixtures), and every nested ci-local.sh
#     it starts gets its own CI_LOCAL_SLOT_ROOT or an unbounded CI_LOCAL_JOBS,
#     so it never waits behind the slots of the gate that is running it.
run_group --wait "ci-local.sh concurrency and failure-reporting contract" \
  bash scripts/test-ci-local-concurrency.sh

# 0b'. The gate's dependencies on its host machine (#3127): bash >= 4, a
#      CPU-sized budget, and unsigned fixture commits. Seconds, via probes.
run_step "ci-local.sh machine-dependency contract" \
  bash scripts/test-ci-local-machine-deps.sh

# 0c. The gate's own change-scoping contract (#1985). Third, for the same reason
#     0b is second: `--changed` can remove the two most expensive steps from a
#     run, and the only thing standing between that and a false green is the
#     rule that a skipped step is reported as a third state rather than as a
#     pass. Runs in seconds against git fixtures, via `--scope-probe`, never a
#     second full gate.
run_step "ci-local.sh change-scoping contract" \
  bash scripts/test-ci-local-changed-scope.sh

# 0c2. The dependency-bootstrap decision (#2562). Fixtures only, via
#      `--deps-probe`; it never runs npm.
run_step "ci-local.sh dependency bootstrap decision" \
  bash scripts/test-ci-local-bootstrap.sh

# 0c3. When the go test steps record a passing tree (#2700). A stub `go`, so
#      seconds; pre-push validate trusts this record to skip the suite.
run_step "ci-local.sh go test pass record" \
  bash scripts/test-ci-local-go-pass-stamp.sh

# 0c3a. The Go test cache split (#3208): the skip accounting's cached-package
#       count, -count=1 only under CI_LOCAL_NO_TEST_CACHE=1, and the
#       always-uncached runner's stale-entry failure. Stub `go`, so seconds.
run_step "go test cache and always-uncached list" \
  bash scripts/test-go-test-cache.sh

# 0c3b. The Go shard partitioner (#3209): stable crc32 buckets, `serial` pins in
#       shard 1, exact-once failures named, the rest excluding sharded packages,
#       and the finalize step's record rule. Stub `go`, so seconds.
run_step "go test shard partitioner" bash scripts/test-go-test-shard.sh

# 0c4. When the gate reuses a passed tree and what it records (#2784). A stub
#      binary and one trivial step, so seconds.
run_step "ci-local.sh gate ledger reuse" \
  bash scripts/test-ci-local-gate-reuse.sh

# 0c5. The fast TypeScript typecheck and the #3312 reproduction (#2847): runs
#      `--fast` once, in a throwaway worktree with #3312's grep-for-symbol.ts
#      overlaid, and asserts the type error fails it in under 120 s, then stops
#      the nested run at the SDK step's verdict. Seconds.
run_step "ci-local.sh fast TypeScript typecheck (#3312 reproduction)" \
  bash scripts/test-ci-local-fast-typecheck.sh

# 0d. The machine-state backstop's own regression suite (#2311), before the
#     steps it watches: the last step trusts it to go red when a run removes or
#     changes the developer's ~/.nightgauge data. Seconds, against a fake HOME.
run_step "state-backstop.sh regression suite" bash scripts/test-state-backstop.sh

# 1. Go build + tests (internal/ + cmd/)
# -json so the skip accounting has events to read (#474): a package whose tests
# all SKIPPED still prints `ok`, so without it a guard that stopped guarding is
# indistinguishable from one that passed. Piped back through
# go-test-json-echo.py so the log stays readable.
#
# `--changed` (#1985) may skip the two TEST passes below — never `go build`,
# never `gofmt`: those are seconds, and a compile error is not confined to the
# package that changed. The decision is made once, here, and both suites report
# the same reason.
#
# Both test passes set -timeout, the per-package-binary hang guard, instead of
# go test's 10m default (#2269). That default is sized for one package on a
# quiet box; this gate admits concurrent gates on purpose and accepts that
# they run slower. internal/execution and internal/orchestrator are the
# longest suites and spend their time spawning git and shell fakes, so their
# wall time grows with contention for the CPU. internal/orchestrator's tests
# call t.Parallel() unless they touch shared state (#3144), but one process
# forks under Go's process-wide fork lock, so its spawns still run one at a
# time and the package gains far less than its test count suggests:
#
#   2026-11-16, 30-core Apple M, one package alone, load 4-8, before -> after
#   #3144: internal/orchestrator 187s -> 132s plain, 241s -> 281s race
#   (unsharded); its 8 gate shard steps 4 at a time, 142s -> 133s.
#
#   2026-12-13, 30-core Apple M, unsharded `go test -count=1 ./...` from the
#   root, load 4-11, e065268df^ -> after #3144: internal/orchestrator
#   224s -> 243s plain, 291s -> 444s race. In the whole tree, unlike the
#   one-package-alone figures above, the parallel tests make the package
#   slower, by about half under -race: one package run spawns ~18,800 git processes, ~12 ms
#   each through the fork lock, most from scheduler code paths (rev-parse
#   --git-common-dir / --absolute-git-dir, diff --name-only, publication-
#   boundary checks), not from test fixtures.
#
#   2026-09-29, 12-core Apple M, one package alone, load 25-130:
#     internal/execution    124s plain, 146s race; 64-71s CPU incl. children,
#                           ~3,460 git invocations
#     internal/orchestrator 148s plain, 176s race; 101-113s CPU incl. children,
#                           ~6,600 git invocations
#   2026-09-28, two gates at CI_LOCAL_JOBS=2 plus two focused go test runs,
#   load ~39: both packages hit the 10m default ("test timed out after 10m0s").
#
#   2026-12-28, 30-core Apple M, load 45-110: internal/orchestrator/stages,
#   then unsharded, hit 20m in both rest passes while its tests were still
#   progressing. It was sharded (scripts/go-test-shards.txt) rather than the
#   timeout raised (#4528).
#
# 20m was twice the worst seen when it was set. A hang still fails the step; it
# just takes 20 minutes, not 10, to say so.
GO_TEST_TIMEOUT=20m
#
# Neither pass sets -count=1 (#3208): an unchanged package replays its last
# result from Go's test cache, whose key already covers the package's sources
# and deps, the flags, the toolchain, go.mod/go.sum, and every env var and file
# the test process reads through package os. What it cannot see — a script a
# child process reads on the test's behalf, the real worktree's git state, the
# network, the clock — is named in scripts/go-test-uncached.txt, and
# scripts/go-test-uncached.py runs those tests again with -count=1 after each
# pass. A toolchain or go.mod change already misses the cache, so no run needs
# the knob for that. CI_LOCAL_NO_TEST_CACHE=1 runs both passes fully uncached.
# The hosted workflows still run every package with -count=1.
# Mirrors the race half of ci.yml's "Test (plain and race, concurrently)" step
# (#493, merged with the plain pass in #1218), which replaced the
# internal/orchestrator-scoped step from #428 — one race pass, not two. The
# scoped step existed because the race detector is the only thing that fails
# when a drainBackground() join is deleted from a test body, and that argument
# was never specific to one package. THAT DECISION IS UNCHANGED by anything
# below; only its stated cost moved.
#
# Measured whole-tree cost, with the date and the machine class next to the
# number this time (#1985):
#
#   #1218,  2026-09-04, Apple M-series, idle:  168s plain -> 178s race  (+6%)
#   #1991,  2026-09-22, idle 12-core Apple M:  194s plain -> 202s race  (+4%)
#
# So the +6% conclusion holds: the race detector is nearly free on top of the
# plain run, not the ~3x once feared. What the second row adds is the OTHER
# number, which the first row never stated — the two passes together are ~396s
# of a 10m31s gate, about 63% of it, and on a diff that cannot reach Go neither
# pass can observe the change. That is the case `--changed` answers.
#
# A 288s/297s figure was reported on 2026-09-22 and withdrawn by its author the
# same day: it was taken while load from a concurrent gate was still draining.
# It is recorded here only so the next reader does not rediscover it and
# conclude this comment is stale. Any number quoted here must carry the date and
# the machine state it was taken under, for exactly that reason.
#
# On a box running a second gate both passes are slower, which is the budget
# above doing its job rather than a regression.
#
# Sharding (#3209). Go runs one package's top-level tests one after another
# unless they call t.Parallel(), so the slowest package set the floor of each
# pass: internal/orchestrator took 453s plain and 445s race of a 13m26s gate.
# The packages in scripts/go-test-shards.txt now run as N `go test -run`
# processes each, every other package runs in one `go test` over the rest, and
# each of those is its own `run_group --wait` step, plain and race alike. So each
# holds ONE slot of the machine-wide budget and the Go suite never runs more
# than CI_LOCAL_JOBS heavy steps (#1983); CI_LOCAL_SERIAL=1 still runs them all
# inline. The labels come from the config alone, so `--list-steps` is still
# instant, and a shard count change shows up in scripts/ci-local-steps.txt.
#
#   go test shard plan   serial, first: lists the sharded packages' tests and
#                        fails before anything starts when a test is in no shard
#                        or in two, or a `serial` pin names a missing test.
#   ... rest, shards     grouped, the rest first, then the shards slowest first.
#   finalize             serial, after the final run_group_wait below: merges the
#                        plain events into go-test.json, checks every sharded test
#                        ran exactly once per pass, runs the skip accounting, and
#                        writes go-test-pass.tree when every step passed and the
#                        tree is unchanged since the plan step.
GO_TEST_STATE="$LOG_DIR/go-test"
GO_TEST_FINALIZE_LABEL="go test shard coverage, skip accounting and pass record"
GO_TEST_STEPS=()
while read -r _pass _pkg _index _count; do
  GO_TEST_STEPS+=("$_pass $_pkg $_index $_count")
done < <(python3 scripts/go-test-shard.py steps)
if [ "${#GO_TEST_STEPS[@]}" -eq 0 ]; then
  echo "ERROR: scripts/go-test-shard.py steps listed no shard steps" >&2
  exit 1
fi
go_shard_label() { # <plain|race> <import path> <i> <N>
  local race=""
  [ "$1" = race ] && race=" -race"
  printf 'go test%s %s shard %s/%s' "$race" "${2#github.com/nightgauge/nightgauge/}" "$3" "$4"
}

# skip_go_test_steps <reason> — every step after the plan, by name (#983).
skip_go_test_steps() {
  skip_step "go test ./... except sharded packages" "$1"
  skip_step "go test -race ./... except sharded packages" "$1"
  local step
  for step in "${GO_TEST_STEPS[@]}"; do
    # shellcheck disable=SC2086 # four words by construction
    skip_step "$(go_shard_label $step)" "$1"
  done
}

# 0e. TypeScript workspace typecheck (#2847), before the Go build so that under
#     `--fast` a type error is the first thing reported. Reads tracked files and
#     installed dependencies only, never build output; see ts_workspace_plan.
#     LEFT OUT: a package that depends on another workspace package, because
#     that dependency's types are its build output. packages/nightgauge is left
#     out for that reason (it imports @nightgauge/sdk via dist/index.d.ts) and
#     is typechecked by the full gate after "Build SDK types".
if ! TS_PLAN="$(ts_workspace_plan)"; then
  echo "! cannot read the TypeScript workspace packages from package.json [INFRASTRUCTURE — the checks could not run]" >&2
  exit 2
fi
while IFS="$(printf '\t')" read -r _ts_dir _ts_kind _ts_reason; do
  [ -n "$_ts_dir" ] || continue
  if [ "$_ts_kind" = excluded ]; then
    if [ "$FAST_MODE" -eq 1 ] && [ "$LIST_STEPS" -eq 0 ]; then
      echo ""
      echo "⊘ TypeScript typecheck $_ts_dir is not in the fast subset: it $_ts_reason."
      echo "  The full gate typechecks it after the build."
    fi
    continue
  fi
  _ts_label="$(ts_typecheck_label "$_ts_dir" "$_ts_kind")"
  if [ "$FAST_MODE" -eq 1 ] && [ "$LIST_STEPS" -eq 0 ] && ! ts_package_touched "$_ts_dir"; then
    echo ""
    echo "⊘ $_ts_label"
    echo "  not touched — $TS_TOUCH_REASON. Not run by --fast; the full gate runs it."
    continue
  fi
  if [ "$_ts_kind" = script ]; then
    run_step --fast "$_ts_label" npm run typecheck --workspace="$_ts_dir"
  else
    # The package's own compiler, not the root one: a workspace package can pin a
    # different TypeScript (the SDK does), and the build uses that one.
    run_step --fast "$_ts_label" npm exec --no --workspace="$_ts_dir" -- tsc --noEmit -p .
  fi
done <<EOF
$TS_PLAN
EOF

decide_go_scope
run_step "go build ./..." go build ./...
if [ "$GO_SCOPE_RUN" -eq 0 ]; then
  skip_step "go test shard plan" "--changed, and $GO_SCOPE_REASON"
  skip_go_test_steps "--changed, and $GO_SCOPE_REASON"
else
  run_step "go test shard plan" \
    bash scripts/ci-local-go-test.sh --prepare "$GO_TEST_STATE" "$LOG_DIR/go-test-pass.tree"
fi
if [ "$GO_SCOPE_RUN" -eq 1 ] && [ "$LIST_STEPS" -eq 0 ] && [ ! -s "$GO_TEST_STATE/plan.json" ]; then
  # Every shard would only fail for want of a plan; the plan step names the defect.
  skip_go_test_steps "the go test shard plan step failed"
elif [ "$GO_SCOPE_RUN" -eq 1 ]; then
  run_group --wait "go test ./... except sharded packages" \
    bash scripts/ci-local-go-test.sh --rest "$GO_TEST_TIMEOUT" "$GO_TEST_STATE"
  run_group --wait "go test -race ./... except sharded packages" \
    bash scripts/ci-local-go-test.sh --rest --race "$GO_TEST_TIMEOUT" "$GO_TEST_STATE"
  for _step in "${GO_TEST_STEPS[@]}"; do
    read -r _pass _pkg _index _count <<<"$_step"
    _race=()
    [ "$_pass" = race ] && _race=(--race)
    run_group --wait "$(go_shard_label "$_pass" "$_pkg" "$_index" "$_count")" \
      bash scripts/ci-local-go-test.sh --shard ${_race[@]+"${_race[@]}"} "$GO_TEST_TIMEOUT" \
      "$GO_TEST_STATE" "$_pkg" "$_index"
  done
fi
# The gofmt of the toolchain go.mod selects, not the one first on PATH (#3192).
# Formatting changes between Go releases: when go.mod moved to go1.27.4, CI's
# gofmt (setup-go reads go.mod) rejected two files that go1.26.11's gofmt on the
# operator's PATH accepted, and the gap first showed in the merge group, where
# the heavy jobs run. `go env GOROOT` names the toolchain GOTOOLCHAIN=auto
# switched to, which fixes an older Go on PATH but not a newer one (auto never
# downgrades), so scripts/check-gofmt.sh fails first when `go env GOVERSION` is
# not go.mod's toolchain.
run_step --fast "gofmt -l ./internal ./cmd" bash scripts/check-gofmt.sh

# 1a. Go repository-policy tests (#2847) — internal/gittest holds the tests that
#     police the rest of the Go tree, such as TestNoDirectGitSpawnsInTests. They
#     run inside `go test ./...` too, minutes later; this cheap step puts them in
#     the fast subset, where a policy failure costs seconds, not a gate.
run_step --fast "Go repository-policy tests" go test ./internal/gittest/

# 1a2. Clean-install AC judge replay (#3501): gate G1's fixture, criteria and a
#      recorded diff through the pr-create judge, offline. Unscoped, because
#      --changed does not see fixture/ or testdata/ edits as Go inputs.
run_step "clean-install AC judge replay" go test ./tests/clean-install/

# 1b. branch-merged-check.sh regression suite — the shell-side decision
#     procedure `git branch -D` reclaim decisions defer to (docs/GIT_WORKFLOW.md
#     § After Merge). Kept aligned with the Go sweep's own ancestry-acceptance
#     door (#593).
run_group "branch-merged-check.sh regression suite" \
  bash scripts/test-branch-merged-check.sh

# 1b2. post-merge-check.sh regression suite — the OTHER verification idiom
#      AGENTS.md mandates and that hand-writing gets wrong (#1038). Its two
#      motivating states — an empty check-run list and a still-running check —
#      cannot be produced on demand against live CI, so they are only ever
#      exercised here.
run_group "post-merge-check.sh regression suite" \
  bash scripts/test-post-merge-check.sh

# 1b2a. publish-vsix-set.sh regression suite — the registry publish loop. Its
#       motivating state is a partial release: the v0.4.2 Open VSX publish had
#       one target land, the next hit a 503, and the third was never attempted,
#       so the release advertised a version most platforms could not install and
#       a re-run could not repair it. Neither a transient 5xx nor an
#       already-published conflict can be produced on demand against a live
#       registry, so they are only ever exercised here.
run_group "publish-vsix-set.sh regression suite" \
  bash scripts/test-publish-vsix-set.sh

# 1b2a. npm-audit-check.js regression suite. A package flagged only because it
#       depends on a vulnerable one carries no advisory of its own; allow-listing
#       the root advisory must cover it, or no transitive advisory without an
#       upstream fix can ever be allow-listed.
run_group "npm-audit-check.js regression suite" \
  bash scripts/test-npm-audit-check.sh

# 1b2a2. automation-trigger.sh template expansion suite. Issue titles and labels
#        are untrusted; they must land in the action JSON as string content and
#        never rewrite its keys (#3967).
run_group "automation-trigger.sh regression suite" \
  bash scripts/test-automation-trigger.sh

# 1b2b. sign-macos-binaries.sh regression suite. The state it must handle
#       correctly is the one that exists today: no Apple credentials, so it has
#       to be a clean no-op rather than a release-breaking failure. It must also
#       never report success for a signature that does not verify, since a
#       broken signature is worse than none because it looks deliberate. Neither
#       state can be produced against real codesign without a certificate.
run_group "sign-macos-binaries.sh regression suite" \
  bash scripts/test-sign-macos-binaries.sh

# 1b2c. malware-scan.sh regression suite — the artifact scan that now gates
#       every release and Marketplace publish. Its failure mode is silence:
#       `clamscan` exits 0 both for a clean artifact and for one it never read
#       (measured: `--max-filesize=1M` on the real .vsix reports "Data scanned:
#       0 B" and exits 0). The gate therefore asserts a floor on bytes actually
#       scanned, and this suite is what proves that floor can fail. The arms
#       are stubbed so they run without ClamAV installed; a real-clamscan arm
#       asserts the tool still emits the summary fields the script parses, so
#       the stubs cannot drift. No arm writes an EICAR sample -- this suite
#       runs only on developer machines, where a lasting file would trip real
#       antivirus. clamscan spools the gate's canary to a short-lived file.
run_group "malware-scan.sh regression suite" \
  bash scripts/test-malware-scan.sh

# 1b2c'. VirusTotal release gate (#2946) — vt-scan.sh and release-scan-gate.sh,
#       which hold a GitHub Release as a draft until every file in it, and every
#       binary and JS bundle inside its VSIXs and tarballs, scans clean. Both
#       suites run offline against a local stand-in for the VirusTotal v3 API
#       (scripts/testdata/vt-scan/stub-api.py) and a stub `gh`, so no arm needs
#       a key or reaches VirusTotal. The failure they guard is a gate that
#       passes when it should not: every arm that is not a parsed, clean
#       report must keep the draft, and the second suite is the offline proof
#       of AC7's two paths (a forced detection stays a draft; clean publishes).
run_group "vt-scan.sh regression suite" \
  bash scripts/test-vt-scan.sh
run_group "release-scan-gate.sh draft-hold harness" \
  bash scripts/test-release-scan-gate.sh

# 1b2c''. verify-archive-binaries.sh regression suite (#3064, #3798) — the
#       check that release.yml and staging.yml run after GoReleaser, proving
#       each archive (and so the Homebrew cask) carries the exact bin/ binary
#       the VSIX of that target bundles (the Developer ID-signed one) and no
#       skills/ tree. Fixture tarballs cover identical (0), a differing binary
#       or an archive that ships skills/ (1) and a missing or ambiguous input
#       (2, HARNESS ERROR).
run_group "verify-archive-binaries.sh regression suite" \
  bash scripts/test-verify-archive-binaries.sh

# 1b2c'''. verify-darwin-universal.sh regression suite (#3161) — the check that
#       release.yml and staging.yml run after packaging, proving both darwin
#       VSIXs and both darwin bin/ binaries are the one signed universal
#       Mach-O. Fixture lipo builds cover all universal (0), a thin or
#       different binary (1) and a missing input (2, HARNESS ERROR).
run_group "verify-darwin-universal.sh regression suite" \
  bash scripts/test-verify-darwin-universal.sh

# 1b2c-notifier. build-darwin-notifier.sh regression suite (#3249): builds the
#       notifier app and asserts its bundle id, universal executable, and that
#       a bad invocation exits 2 without posting a banner.
run_group "build-darwin-notifier.sh regression suite" \
  bash scripts/test-build-darwin-notifier.sh

# 1b2d. check-shipped-code.sh regression suite (#2320, #2321) — the scan of
#       what the VSIX ships for the shapes a static malware scanner matches on
#       (a fetch piped into a shell, a base64 decode). The scan itself runs
#       where a VSIX is built (release.yml, staging.yml, marketplace-publish.yml
#       and check-runtime-assets.sh); this suite proves it can fail, on seeded
#       fixtures, in the dist and the VSIX form.
run_group "check-shipped-code.sh regression suite" \
  bash scripts/test-check-shipped-code.sh

# 1b3. scrub-evidence.sh regression suite (#1335) — the second of the two
#      layers that must each stop a credential reaching a public artifact. The
#      first is the output-channel sanitizer, which matches secret SHAPES; this
#      one matches the exact VALUES the harness was handed, so a credential in a
#      format nobody has a pattern for is still caught. It only ever runs inside
#      the clean-install container, which no ordinary change exercises — so
#      without this step the layer is unverified until the next incident.
run_group "scrub-evidence.sh regression suite" \
  bash scripts/test-scrub-evidence.sh

# 1b4. capture-cli-help.sh regression suite (#1617) — the capture script
#      installs third-party CLIs and runs them. Its safeguards (no credential
#      reaches a child, only --help runs, the mktemp prefix is removed, a call
#      past its timeout is killed with everything it started) are exercised
#      only here, against stubs: a real capture downloads every CLI, which no
#      ordinary change does. It writes nothing outside its own temp dirs.
run_group "capture-cli-help.sh regression suite" \
  bash scripts/test-capture-cli-help.sh

# 1b5. adapter-canary.sh regression suite (#1639) — the scheduled latest-CLI
#      canary's implementation. Exercised against fixtures and a stubbed gh,
#      never a live install of every manifest CLI (that is the workflow's own
#      daily/PR run): the report job's exact-title
#      dedupe, and the stub-provider's own bounded start/stop.
run_group "adapter-canary.sh regression suite" \
  bash scripts/test-adapter-canary.sh

# 1b6. platform-smoke.sh regression suite (#754, #2401) — the production
#      canary's own logic against a local mock server: a 401 fails loudly, a
#      wrong response shape fails, a missing token fails before any request,
#      and the token never reaches the output. Its header always said this
#      gate ran it; until #2404 nothing did.
run_group "platform-smoke.sh regression suite" \
  bash scripts/test-platform-smoke.sh

# 1c. CI change-class gate (#647) — drives scripts/ci-change-class.sh against
#     real git fixtures AND asserts .github/workflows/ci.yml still consumes its
#     outputs. Mirrors ci.yml's own ungated step in the Go job; the wiring half
#     is what makes the gate impossible to document without shipping.
run_group "CI change-class gate regression suite" \
  bash scripts/test-ci-change-class.sh

# 2. Generated files must be in sync
run_step "make generate-ipc-client" make generate-ipc-client
run_step "generated IPC client in sync" \
  git diff --exit-code packages/nightgauge/src/services/IpcClient.generated.ts

# 2b. Canonical terminal-kind rule table (#306) — the generated SDK module and
#     the behaviour golden must be exactly what table.json renders.
run_step "terminal-kind table consumers in sync" make check-terminal-kind-table

# 2c. Platform operation registry (#750) — api/generated/go/platform/operations.gen.go
#     must be exactly what api/platform-operations.yaml renders. That file carries
#     each operation's credential requirement, which is what the conformance test
#     in internal/platform checks call sites against; a hand-edited copy is a
#     contract nobody reviewed.
run_step "platform operation registry in sync" make check-platform-operations

# No step here for the hand-rolled-platform-request gate (#750): it is enforced
# by TestPlatformRawHTTP_RealPackageIsClean, which step 1's `go test ./...`
# already runs — and which ci.yml runs UNGATED via `go test ./internal/preflight/`.
# `nightgauge preflight platform-raw-http` is the human/skill-facing entry point
# for the same check, not a second gate.

# 3. npm audit allow-list
run_step "npm audit allow-list" node scripts/npm-audit-check.js

# 3a. semgrep (ADR-023 Decisions 1 and 8): the repository's SQL and shell rules,
#     their fixtures, and the allow-list. semgrep is a Python tool this gate does
#     not bootstrap, so a machine without it skips the step by name and the
#     pull request's `Semgrep` job runs it. Install the pinned version with
#     `pip install -r .github/requirements-semgrep.txt`.
if command -v "${SEMGREP:-semgrep}" >/dev/null 2>&1 || [ "$LIST_STEPS" -eq 1 ]; then
  run_step "semgrep (ADR-023 rules)" bash scripts/semgrep-check.sh
else
  skip_step "semgrep (ADR-023 rules)" \
    "semgrep is not installed; pip install -r .github/requirements-semgrep.txt"
fi

# 4. SKILL.md metadata validation. Self-test first, same reasoning as 11 and 5b:
#    the validator reported `missing required field: metadata.source` once, on a
#    file that provably had it and validated clean five times over the identical
#    tree, because a frontmatter block that never closed handed the field checks
#    a truncated buffer (#856). A torn read now fails under its own UNREADABLE
#    message and exit code rather than wearing a missing field's costume — a
#    nondeterministic gate teaches operators to re-run until green, which is the
#    same as not having the gate.
run_step "SKILL.md metadata gate regression suite" \
  bash scripts/test-validate-skill-metadata.sh
run_step --fast "SKILL.md metadata" bash scripts/validate-skill-metadata.sh

# 5. Publication boundary — allowlist, fail-closed. Catches private-class content
#    before it is pushed rather than after CI rejects it.
#
#    Scope is the tracked tree PLUS untracked, non-ignored files (#716). Those
#    are the newest content in a change and the guard used to skip them
#    silently, so this step handed back a pass it had not earned and CI failed
#    on the very files it never opened. A run that scanned untracked files says
#    so on its success line; one that exits non-zero names them inline.
run_step --fast "publication boundary" python3 scripts/publication-boundary-check.py

# 5-i. The allowlist changes alone (#1970), on this branch. The workflow runs
#      scripts/check-boundary-allowlist-isolation.sh on every pull request;
#      until #2371 this gate ran only that script's self-test (5b-ii), so a
#      branch that changed the allowlist together with other files passed
#      here and failed CI. The base is the changed set's, origin/main...HEAD,
#      and the check reads commits, as CI does: an uncommitted edit is not
#      part of what a push sends. Without origin/main the script cannot list
#      the changed files and fails closed, saying so.
run_step "publication boundary allowlist changes alone" \
  bash scripts/check-boundary-allowlist-isolation.sh origin/main HEAD

# 5a. Credential scan — scripts/credential-scan.sh, gitleaks over full history
#     with .gitleaksignore (mirrors .github/workflows/credential-scan.yml).
#     The header listed it as never skipped; until #2075 no step ran it, and
#     PR #2073 passed this gate and failed CI's scan. A missing gitleaks is
#     INFRASTRUCTURE, never a pass.
run_step "credential scan (tree + full history)" bash scripts/credential-scan.sh
# 5a-ii. The custom .gitleaks.toml rules fire on what they exist for and stay
#     quiet on secret references (#1770). Fixtures are built at run time.
run_step "Credential-scan rules regression suite" bash scripts/test-credential-scan-rules.sh
# Grouped since #3143: every case runs gitleaks inside a fresh repository under
# its own `mktemp -d`, seeded by copying the scanner and .gitleaks.toml (reads).
# It writes nothing in this checkout.
run_group "Credential-scan scope regression suite" bash scripts/test-credential-scan.sh

# 5b. Publication boundary self-test — proves the guard still fails closed
#     (mirrors .github/workflows/publication-boundary.yml's second step).
#     Grouped since #3143. It writes only its claimed sandbox under
#     ${TMPDIR}/nightgauge-pubboundary-sandboxes/run.* (a detached worktree at
#     HEAD, its fixtures and its index) plus that worktree's registration in
#     the shared .git, which concurrent gates already share by design (#1697).
#     The checkout is never written (#713), so the boundary scan (step 5,
#     serial, before it) and every tree reader after it see the same tree.
run_group --wait "Publication boundary regression suite" bash scripts/test-publication-boundary.sh

# 5b-iii. Rename carry-over (#837) — hermetic, ~0.3s. Deliberately NOT a case
#     in the suite above: exercising a rename means `git mv`-ing a real tracked
#     file, and that suite is re-run inside sandboxes and SIGKILLed mid-run by
#     the hermeticity tests below. A kill between the mv and the restore breaks
#     the checkout. This builds its own throwaway repo instead.
run_step "Publication boundary rename carry-over" \
  python3 scripts/test-publication-boundary-rename.py

# 5b-i-b. Derived reference ceiling (#1078) — the ceiling is inferred from merge
#     history rather than recorded, so the inference is load-bearing. The case
#     that matters is that a pull-request TITLE cannot raise it: the mark comes
#     from text an author partly controls, and a raised ceiling weakens the rule
#     silently. Same throwaway-repo shape as the rename suite, for the same
#     crash-safety reason.
run_step "Publication boundary derived ceiling" \
  python3 scripts/test-publication-boundary-ceiling.py

# 5b-i-c. Branch-local ceiling lag and baseline erosion (#1129) — the derived
#     ceiling is per-branch and `git merge origin/main` does NOT advance it
#     (the merge is the second parent), while `tree_baseline` is one global
#     integer compared against a count that GROWS as the ceiling falls. The two
#     together blocked a branch with references it never wrote. Same
#     throwaway-repo shape: these cases need controlled merge topology.
run_step "Publication boundary ceiling lag and erosion" \
  python3 scripts/test-publication-boundary-erosion.py

# 5b-ii. Publication boundary suite hermeticity (#713, #722) — the suite plants
#     deliberately-forbidden fixtures, so two properties have to hold and
#     neither is self-evident from reading it: a SIGKILLed run leaves the
#     operator's checkout byte-identical, and the worktree registration such a
#     run leaks (trap cannot catch SIGKILL, and prune cannot remove an entry
#     whose directory survives) is reclaimed by the NEXT run. Both are asserted
#     by doing it for real, which costs one extra full suite run.
# 5b-i. Attribution helpers (#832) — the hermeticity assertions below scope
# themselves to what the SUITE writes rather than to global repo state. A
# scoped assertion that scoped away the real failure would be silently useless,
# so the scoping has its own tests. Costs ~1s: no tree scan.
run_step "Publication boundary attribution" \
  bash scripts/test-publication-boundary-attribution.sh

# Grouped since #3143. It writes only its own harness root under
# ${TMPDIR}/nightgauge-pubboundary-sandboxes/harness.* (the suites it starts and
# kills nest inside it) and a tally under `mktemp`. Its assertions are scoped to
# that root, so the concurrent standalone suite above is not its leak: dirt is
# attributed to suite-owned paths (#832), only worktrees that VANISH count, and
# additions by a concurrent session are ignored (#1697).
run_group "Publication boundary suite hermeticity" \
  bash scripts/test-publication-boundary-hermeticity.sh

# 5b-ii. Allowlist-isolation self-test (#1970): proves the check that step 5-i
#        runs on this branch still fails closed.
run_step "Publication boundary allowlist isolation regression suite" \
  bash scripts/test-check-boundary-allowlist-isolation.sh

# 5b-iii. The pre-push guard (#2365) — the boundary checked before a push to
#     the public repository, which CI only sees after GitHub has stored it.
#     Real pushes through the hooks npm install installs, into throwaway
#     repositories; no tree scan of this checkout. Grouped since #3143: the
#     repositories, remotes and hook directories all live under its own
#     `mktemp -d`, with a hermetic git config (GIT_CONFIG_GLOBAL=/dev/null). It
#     only reads this checkout, copying the guard's scripts into them.
run_group "Publication push guard regression suite" \
  bash scripts/test-publication-push-guard.sh

# 5c. Band-vocabulary reintroduction gate (#582) — fails on hand-inlined band
#     closed sets / regex alternations in production source, outside the
#     allowed surfaces (spike #568 §5).
run_step --fast "band-vocabulary reintroduction gate" python3 scripts/check-band-vocabulary.py

# 5d. Band-vocabulary gate self-test — proves the gate still fails closed.
run_group "Band-vocabulary gate regression suite" bash scripts/test-band-vocabulary-check.sh

# 5e. Stale-visibility-prose reintroduction gate (#697) — fails on a tracked
#     artifact unconditionally asserting this repository is private, the
#     exact shape all four #697 instances took.
run_step --fast "visibility-prose reintroduction gate" python3 scripts/check-visibility-prose.py

# 5f. Nonexistent-workflow-reference gate (#545) — fails when a tracked file
# names a `.github/workflows/*.yml` path that does not exist. Self-test first:
# a gate nothing exercises degrades into an unconditional pass.
run_group "Workflow-reference gate regression suite" bash scripts/test-workflow-refs-check.sh
run_group "Marketplace channel regression suite" bash scripts/test-marketplace-channel.sh
run_group "Release channel wiring suite" bash scripts/test-release-channel-wiring.sh
# The margin scan (#3192): RC margin builds and the release gate that requires a
# margin-clean RC on the tag's commit, against stub make/sign/gh.
run_group "Release margin scan suite" bash scripts/test-release-margin.sh
run_group "gofmt toolchain check suite" bash scripts/test-check-gofmt.sh
run_group "Main build version regression suite" bash scripts/test-main-build-version.sh
run_group "Playwright OS deps regression suite" bash scripts/test-playwright-os-deps.sh
run_group "VSIX host-target regression suite" bash scripts/test-vsix-host-target.sh
run_group "Release channel verification regression suite" bash scripts/test-verify-release-channels.sh
run_step --fast "nonexistent-workflow-reference gate" python3 scripts/check-workflow-refs.py

# 5f1. Workflow action SHA-pin gate (#1782) — every `uses: owner/repo@sha` in
#     .github/ must resolve on GitHub, and every ref must be a commit SHA.
#     Self-test first, against a local stub API. The gate asks GitHub only
#     about pins its per-SHA cache (in the clone's git dir) has not seen, so a
#     warm run makes no request; a pin it cannot ask about (offline, rate
#     limited) prints HARNESS ERROR and is reported as INFRASTRUCTURE, never
#     as a pass. Mirrors .github/workflows/lint.yml.
run_step "Action-pin gate regression suite" bash scripts/test-check-action-pins.sh
run_step --fast "workflow action pins resolve" python3 scripts/check-action-pins.py

# 5f1b. Declared-versus-locked gate (#3268) — every workspace's declared range
#      must be satisfied by the version package-lock.json installs. Self-test
#      first. Mirrors .github/workflows/lint.yml.
run_step "Declared-versus-locked gate regression suite" bash scripts/test-check-lock-satisfies-declared.sh
run_step --fast "lock satisfies declared ranges" node scripts/check-lock-satisfies-declared.mjs

# 5f2. Proposal-artifact validator regression suite (#1304) — the schema gate
# between the read-only model job and the write job in release-watchdog.yml
# and continuous-improvement.yml. Every case is a shape the gate must reject.
run_group "Proposal-artifact validator regression suite" bash scripts/test-validate-proposal-artifact.sh
run_group "PR-review gate/render regression suite" bash scripts/test-pr-review.sh
run_group "npm CLI install regression suite" bash scripts/test-install-npm-cli.sh
run_group "syft install regression suite" bash scripts/test-install-syft.sh

# 5g. CLA gate regression suite (#976) — spawns the real .github/scripts/cla-check.mjs
#     against a local HTTP stub and pins its bounded retry: a transient 5xx/429
#     or socket failure is retried, every other 4xx is the gate's own verdict and
#     is raised on the first shot. Mirrors .github/workflows/lint.yml's own step
#     (not ci.yml's — this block is the lint.yml mirror region). Costs ~12s: the
#     backoff is deliberately real, because a test-only zero-delay knob would
#     re-open the mutation the timing assertion exists to kill.
run_group "CLA gate regression suite" node --test .github/scripts/cla-check.test.mjs

# 4b. Cache-boundary measurement smoke test
run_step "Cache-boundary measurement smoke" bash scripts/test-measure-cache-boundary-loss.sh

# 4b2. The #2094 App permission walkthrough's own logic (seconds, against a
#      fake binary): a verification script that reads a wrong state as a pass
#      is worse than none.
run_step "doctor-app-permission-walkthrough.sh regression suite" \
  bash scripts/test-doctor-app-permission-walkthrough.sh

# 4b. Test-tree typecheck (#499).
# tsconfig.json covers src/** only, vitest transforms through esbuild
# (transpile-only, so `import type` is erased unresolved), and eslint registers
# the TS parser for tests without a `project` — so nothing typechecked tests/**
# or the Playwright fixtures. A type-only import could name an export that no
# longer exists and the suite stayed green.
# The test tree resolves `@nightgauge/sdk` through the SDK's built dist/**
# declarations. A fresh worktree has no dist/, so build the SDK first exactly
# as ci.yml's "Build SDK types" step does; before #2228 this passed only in a
# checkout where an earlier build had left dist/ behind.
run_step "Build SDK types (for the test-tree typecheck)" \
  npm run build --workspace=@nightgauge/sdk
run_step "VSCode test-tree typecheck" npm run typecheck:tests -w packages/nightgauge

# 4c. Retro engine tests and the model-routing analysis script (#2296, #2297,
# #2298). Neither is reached by the npm workspaces, so both rotted unnoticed:
# the engine could not import and the script no longer type-checked. The
# script imports the SDK source, so it needs the SDK built above.
run_step "Retro engine pytest suite" python3 -m pytest scripts/retro/tests -q
run_step "analyze-model-routing.ts typecheck" \
  npx tsc --noEmit --skipLibCheck --esModuleInterop --module nodenext \
  --moduleResolution nodenext --target es2022 --types node scripts/analyze-model-routing.ts

# 5. ESLint
run_step "ESLint" npm run lint

# 6. Prettier formatting — the #1 cause of avoidable CI failures.
#    Stays SERIAL (#3143): the very next step, `npm run build`, runs
#    generate:contributions, which rewrites packages/nightgauge/package.json only
#    when the manifest has drifted from it (#3150); a synced tree is untouched.
#    On a drifted tree the write still happens, non-atomically, and Prettier
#    checks that file: grouped, it could read it truncated mid-write. Step 9's
#    --check reports the drift itself.
run_step --fast "Prettier format:check" npm run format:check

# 7. Build all workspaces
run_step "npm run build (all workspaces)" npm run build

# 7a. The built skill bundle (#2761). The source tree masks a file the bundler
# forgot, so this runs on dist/, the tree a VSIX is packaged from.
run_step "skill bundle (dist/skills)" \
  go run ./cmd/nightgauge preflight skill-bundle \
  --skills-root packages/nightgauge/dist/skills --source-root skills

# 7a1. The skills a VSIX would carry (#2948). .vscodeignore drops files after
# 7a looks, so this lists the packaged files with `vsce ls` (no VSIX built) and
# runs the same preflight on exactly that subset of dist/skills.
run_step "VSIX skill file list (vsce ls)" bash scripts/check-vsix-skill-files.sh

# 7a2. The built bundle stays self-contained and portable (#2764): an installed
# VSIX carries dist/skills alone, so a relative link out of it is dead, and
# skill text naming packages/nightgauge or a deleted hook breaks elsewhere.
run_step "skill bundle links stay inside dist/skills" \
  python3 scripts/check-mirror-links.py \
  --mirror packages/nightgauge/dist/skills --root packages/nightgauge/dist/skills
run_step "skill bundle portability (dist/skills)" \
  go run ./cmd/nightgauge preflight skill-portability \
  --skills-root packages/nightgauge/dist/skills

# 7a3. ADR 016 overlay gate (#80): live keys, size budget, no restated
# registry facts, thinking/effort pairs; base-skill purity warns until #82.
run_step "overlay gate (ADR 016)" \
  go run ./cmd/nightgauge preflight skill-overlays --skills-root skills

# 7b. Phase markers ↔ PHASE_REGISTRY drift check
# Runs after the SDK build so the script can import PHASE_REGISTRY from
# the workspace package. Catches the class of registry↔skill marker drift
# before it reaches the orchestrator.
run_step "Phase markers ↔ PHASE_REGISTRY" npx tsx scripts/validate-phase-markers.ts

# 8. Tests (single run — NEVER bare vitest which hangs in watch mode)
#    Grouped since #3143, declared HERE because it needs the dist/ that step 7
#    built and starts only after it. No serial step after it writes what it
#    reads: up to the drain they are checks (`--check`, `--check-mirror` into a
#    temp destination, link and contract scans), and the grouped suites after it
#    run in sandboxes. It writes only temporary directories of its own under
#    TMPDIR. It already ran beside the Go suites, so this adds no new load class.
run_group --wait "npm run test (all workspaces)" npm run test -- --run

# 9. Generated package contributions in sync
run_step "Generated VSCode contributions in sync" \
  npx -w packages/nightgauge tsx scripts/generate-package-contributions.ts --check

# 9b. @types/vscode must not exceed engines.vscode. `vsce package` enforces this
# at packaging time (dev-install.sh / release) but no build/test step does — a
# Dependabot bump (#165) raised the types past the engine floor and only broke
# at install. Guard it here so the mismatch fails locally, not at install.
run_step "@types/vscode <= engines.vscode" \
  node packages/nightgauge/scripts/check-engine-types.mjs

# 10. Markdown link check — cross-document reference integrity (root *.md +
#     docs/**). Self-test first: `markdown-link-check` reports `Status: 0` for a
#     request that never completed, and the gate used to fail on that exactly as
#     on a 404 (#1004). Errored requests are now re-probed and sorted into
#     dead / unreachable-from-runner / alive-after-reprobe; the suite pins both
#     directions, so "stop failing on an errored fetch" cannot be satisfied by
#     no longer failing on a dead internal link.
run_group "Link-check gate regression suite" bash scripts/test-check-md-links.sh
run_group --fast "Markdown link check" bash scripts/check-md-links.sh
run_group "Doc script-ref gate regression suite" bash scripts/test-check-doc-script-refs.sh
run_group --fast "Doc script references resolve" bash scripts/check-doc-script-refs.sh
run_group "Decisions index regression suite" bash scripts/test-check-decisions-index.sh
run_group --fast "Decisions index matches docs/decisions" bash scripts/check-decisions-index.sh
run_group "Agent-guidance gate regression suite" \
  bash scripts/test-agent-guidance-check.sh
run_group "Agent-guidance architecture" \
  bash scripts/check-agent-guidance.sh --workspace-block required
# Smart Setup installs this check into downstream repositories from its own
# bundled copy, so the copy must be the canonical file byte-for-byte (issue 1675).
run_group "Smart Setup bundles the canonical agent-guidance check" \
  cmp scripts/check-agent-guidance.sh skills/smart-setup/scripts/check-agent-guidance.sh

# Changelog ↔ release contract (docs/GIT_WORKFLOW.md § Changelog): every
# released tag has a section in CHANGELOG.md and the extension's changelog, and
# no heading is a bare issue number. Self-test first so the gate is proven
# able to go red before it is trusted to be green.
run_group "Changelog gate regression suite" bash scripts/test-check-changelog.sh
run_group "Changelog names every released tag" bash scripts/check-changelog.sh
run_group "Plugin version gate regression suite" bash scripts/test-check-plugin-version.sh
run_group "Plugin version bump decision suite" bash scripts/test-plugin-version-bump.sh
run_group "Plugin has one version and valid skills" bash scripts/check-plugin-version.sh
run_group "Plugin version above the last stable tag" bash scripts/check-plugin-version.sh --main-build
run_group "Plugin install docs gate regression suite" bash scripts/test-check-plugin-install-docs.sh
run_group "Documented plugin install works" bash scripts/check-plugin-install-docs.sh
run_group "RC VSIX fetch regression suite" bash scripts/test-fetch-rc-vsix.sh
run_group "Bundle skill read counter regression suite" bash scripts/test-count-bundle-skill-reads.sh
run_group "Bundle skill source regression suite" bash scripts/test-bundle-skill-source.sh
run_group "Bundle-read run-kind rule regression suite" bash scripts/test-clean-install-bundle-rule.sh
run_group "Plugin hooks run from a path with a space" bash scripts/test-plugin-hooks-path.sh
run_group "Stable move regression suite" bash scripts/test-advance-stable.sh

# 11. Drift-gate self-test — proves the mirror gate below still fails closed
#     rather than passing vacuously, the defect it was created to fix (#539),
#     and that it no longer goes red on a dirty tree it has no quarrel with
#     (#546). Paired with 11b as 5b is paired with 5.
run_group "Mirror drift gate regression suite" \
  bash scripts/test-mirror-drift-gate.sh

# 11a. Agent-skill install targets — Grok/Codex/Claude home copies and
#      --*-only flags, against a throwaway HOME. Self-test includes a
#      vacuous-fail arm (install_grok commented out). Safe in the group only
#      because it runs the installer in a sandbox seeded from `git archive
#      HEAD`: the installer regenerates its repository's plugin-skills mirror,
#      and run against this checkout it made 11b read a half-rebuilt mirror.
#      Arms (g) and (g2) fail if the suite changes `git status --porcelain` or
#      rewrites the checkout's mirror, even with identical bytes.
run_group "Agent-skill install target regression suite" \
  bash scripts/test-install-agent-skills-targets.sh

# 11a2. Issue-body heading contract (#711) — the required-heading table exists
#       in three files (issue-audit SKILL.md, docs/ISSUE_AUDIT.md, and
#       issue-create's authoring rules) and issue-create runs issue-audit as its
#       own terminal gate. When the copies drift, every issue the pipeline
#       authors fails its own audit; that shipped as a WARNING nobody read until
#       #711. Self-test first, same reasoning as 11 and 5b.
run_group "Issue-body contract gate regression suite" \
  bash scripts/test-issue-body-contract.sh
run_step --fast "Issue-body heading contract" \
  python3 scripts/check-issue-body-contract.py

# 11a2. Skill `echo "$VAR" | jq` gate (#1215) — zsh's builtin echo expands
#       backslash escapes, so a JSON `\n` reaches jq as a real newline, the
#       parse aborts, and the caller reads an empty string. On 2026-08-30 that
#       made the issue-audit terminal gate report all five required headings
#       MISSING on an issue that had every one of them. Placed before the mirror
#       drift gate: this is a canonical-skills edit, and 11b will fail anyway if
#       the fix did not reach the mirror. Self-test first, same reasoning as 11.
run_group "Skill echo-into-jq gate regression suite" \
  bash scripts/test-skill-echo-json.sh
run_step --fast "Skill echo-into-jq gate" \
  python3 scripts/check-skill-echo-json.py

# 11a2b. pr-create push-branch suite (#2856) — pr-create must push through
#        `nightgauge git push-branch`, never a bare or forced `git push`.
run_group "pr-create push-branch regression suite" \
  bash skills/nightgauge-pr-create/tests/push-branch.test.sh

# 11a3. Pipefail early-exit gate (#2360) — a command piped into a reader that
#       stops early (grep -q, head, sed q, awk exit) dies of SIGPIPE once the
#       reader is gone, and under pipefail a match then reads as a miss. Two
#       of this gate's own suites went red that way under load with matching
#       content; on a large input it happens every time. Covers every shell
#       script and workflow `run:` block. Self-test first, same reasoning as 11.
run_group "Pipefail early-exit gate regression suite" \
  bash scripts/test-pipefail-early-exit.sh
run_step --fast "Pipefail early-exit gate" \
  python3 scripts/check-pipefail-early-exit.py

# 11b. Plugin skills mirror drift — claude-plugins/nightgauge/skills/ is
#      generated output committed on purpose (the marketplace manifest ships it
#      as the plugin source), so a canonical skills/ edit that never reached it
#      publishes a stale plugin. Mirrors lint.yml's step of the same name.
#
#      Read-only, like every other check in this file: `--check-mirror`
#      regenerates into a temp destination and compares the two trees — paths,
#      contents, symlink targets and the executable bit git tracks — so it
#      neither writes the checkout nor cares what is staged. That matters here
#      specifically — this script is run BECAUSE you have uncommitted work, and
#      the previous form (regenerate in place, fail on a dirty index) therefore
#      misfired in its primary use case (#546). When it does report drift, the
#      fix is `bash scripts/install-agent-skills.sh --generate-only`.
run_step --fast "Plugin skills mirror in sync" \
  bash scripts/install-agent-skills.sh --check-mirror

# 11c. Mirror link integrity — the question 11b structurally cannot ask. The
#      drift gate compares the mirror to the generator's own output, so when the
#      generator copied `../../docs/X.md` verbatim into a directory two levels
#      deeper, both sides carried the same ~90 dead links and 11b was green by
#      construction (#831). This gate resolves each link against the file that
#      contains it, which is a fact about the tree rather than about the copy.
#      Self-test first, same reasoning as 11 and 5b.
run_step "Mirror link gate regression suite" \
  bash scripts/test-mirror-link-check.sh
run_step --fast "Mirror link integrity" python3 scripts/check-mirror-links.py

# 11d. Mirror include expansion (#2764) — Claude Code loads a plugin skill as-is
#      and never expands `<!-- include: -->`, so the generator does. 11b proves
#      the mirror matches the generator; this proves the generator expands.
run_step "Mirror include expansion regression suite" \
  bash scripts/test-mirror-includes.sh

# Collect every concurrent step before summarising. Placed HERE, at the very
# end, so a grouped step overlaps the entire serial remainder rather than just
# its immediate neighbours — the Go suites (284s combined) run underneath the
# npm, lint and doc steps instead of in front of them.
#
# Nothing may read a grouped step's result before this point, and nothing does:
# the group is read-only by construction, so no serial step downstream depends
# on one having finished.
run_group_wait

# The Go suite's aggregate step (#3209): it reads every Go step's output, so it
# runs only now that all of them have finished. See the sharding note at the Go
# test steps above.
if [ "$GO_SCOPE_RUN" -eq 0 ]; then
  skip_step "$GO_TEST_FINALIZE_LABEL" "--changed, and $GO_SCOPE_REASON"
else
  run_step "$GO_TEST_FINALIZE_LABEL" \
    bash scripts/ci-local-go-test.sh --finalize "$GO_TEST_STATE" "$LOG_DIR/go-test-pass.tree"
fi

# ci.yml's OpenCode integration step, through the same script (#2300: the tag
# was never compiled here, so a moved run root reached CI red). It runs after
# the groups drain, alone, as it does in CI: two of its tests assert wall-clock
# bounds on a real OpenCode process (a fast-path dispatch, a kill deadline),
# and under the concurrent Go and vitest suites both overran (measured
# 2026-09-30: 23s against a ~4.5s fast path, and a killed run). That timing
# dependency is why it stays serial when the suites above became groups (#3143).
if [ "$GO_SCOPE_RUN" -eq 0 ]; then
  skip_step "OpenCode integration (opencode_integration tag)" \
    "--changed, and $GO_SCOPE_REASON"
else
  run_step "OpenCode integration (opencode_integration tag)" \
    bash scripts/opencode-integration.sh
fi

# ci.yml's `vscode-host` job: a real VSCode activates the built extension and
# plays the demo scenario. `npm run test` is vitest against a mocked `vscode`
# and can never answer "does the extension come up", so before this step a
# change could pass the gate and fail that job (#2476, #2478). It loads `dist/`, which
# step 7 built. Alone, after the groups drain, for the OpenCode step's reason:
# the demo window plays a timed scenario, the same timing dependency that keeps
# it serial (#3143). Linux needs an X server, as in CI;
# macOS and Windows open their own windows.
if [ "$(uname -s)" = "Linux" ] && [ -z "${DISPLAY:-}" ]; then
  run_step "VSCode host smoke tests" \
    xvfb-run --auto-servernum npm run -w packages/nightgauge test:host
else
  run_step "VSCode host smoke tests" npm run -w packages/nightgauge test:host
fi

# LAST: nothing above changed the developer's machine state (#2311). The
# before-listing was recorded ahead of the first step.
run_step "machine state untouched by the run (~/.nightgauge, default STATE, agent homes)" \
  bash scripts/state-backstop.sh verify "$BACKSTOP_DIR/before" "$BACKSTOP_DIR/after"
BACKSTOP_DONE=1

if [ "$LIST_STEPS" -eq 1 ]; then
  exit 0
fi

echo ""
echo "-------------------------------------------------------------------------"
print_timing_summary

print_skip_summary
print_final_verdict
exit $?
