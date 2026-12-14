#!/bin/bash
# Shared guard — locates the nightgauge binary.
#
# Source this from hook wrappers BEFORE invoking $NIGHTGAUGE_BINARY:
#   source "$SCRIPT_DIR/lib/guard.sh"
#
# Resolution order (#3234, #4029):
#   0. $NIGHTGAUGE_BIN — exported by the host that spawns the skill/CLI
#      (the VSCode extension's skillRunner, or the Go binary in auto/CLI mode).
#      Honored first so resolution is identical to the skill cascade (#4029).
#   1. PATH lookup (`command -v nightgauge`)
#   2. $REPO_ROOT/bin/nightgauge (same-repo build, where REPO_ROOT comes
#      from `git rev-parse --show-toplevel`). Development only, see below.
#   3. $CANONICAL_REPO/bin/nightgauge — the canonical repo when invoked
#      from inside a git worktree (`git rev-parse --git-common-dir` → `.git`
#      of the parent worktree). Development only, see below.
#   3a. ~/.nightgauge/bin/nightgauge — the per-user shim (#2765). The
#      extension links it to its own bundled binary on every activation, in
#      whichever editor runs the extension, so hooks resolve from VS Code,
#      VSCodium, Cursor, Windsurf, Insiders and any terminal alike. No
#      editor-specific path is needed to find it.
#   5. ~/go/bin/nightgauge — `go install` default path, common dev setup.
#
# Steps 2-3 gate (#2758): this plugin is user-scoped, so any repository can
# supply a bin/nightgauge, and the `forge auth token` call below would run it
# at source time with credentials in reach. Both steps therefore require
# NIGHTGAUGE_DEV_REPO_BIN=1, set outside the repository and tested before any
# git command, AND a verified core checkout (_ng_repo_bin_trusted).
#
# Sync contract with skills/_shared/PREFLIGHT.md (#3262 → #4029 → #2928 →
# #2929): both cascades carry the same rungs ($NIGHTGAUGE_BIN, PATH, gated
# repo, gated canonical, the signature-gated per-user shim, ~/go/bin). The only
# difference is order: this file tries the development-only repo bins before
# the shim, so NIGHTGAUGE_DEV_REPO_BIN=1 keeps overriding an installed shim;
# skills try the shim first. Neither cascade has an editor-specific path —
# the VSCode extension-directory glob and its install-index lookup went in
# #2929 once the shim became the established path. When changing a step here,
# mirror it in PREFLIGHT.md.
#
# Missing-binary policy (#2765): each wrapper declares what it does when no
# binary resolves by setting `NIGHTGAUGE_HOOK_ON_MISSING_BINARY` BEFORE
# sourcing this file. Every policy exits 0 and writes nothing to stderr on the
# default path, so none of them surfaces as a `stop-hook-error` (#3262).
#   - `skip` (default; an unknown value also means skip) → `[hook-skipped]`
#     side-channel line, exit 0. Best-effort observers: format-on-save,
#     version-check, test-quality, notify, skill-usage-log, inject-context,
#     check-dependencies, and stop-verification, which must skip because
#     blocking a stop without the binary would trap the session.
#   - `announce` → print ONE `{"systemMessage": ...}` line on stdout and exit
#     0. Used only by the SessionStart hook binary-check.sh, so the user sees
#     one visible warning per session that the gates are not running.
#   - `gate` → in a repository that opted in (`_ng_repo_opted_in`), print a
#     PreToolUse deny decision on stdout and exit 0 (`[hook-denied]` in the
#     side-channel log). Claude Code only blocks a PreToolUse call on a deny
#     decision or exit 2, never on exit 1. Elsewhere it behaves like `skip`.
#     Used by workflow-gate and prompt-sanitize.
#
# Silent-by-default rationale (#3262): the Claude CLI surfaces hook stderr
# to the parent agent as a `stop-hook-error` notification regardless of exit
# code. Pre-#3262 the graceful-skip path wrote `[hook-skipped] …` to stderr;
# during the autonomous run of #3224 those notifications occasionally caused
# the LLM to interpret "stop now" and exit early. `NIGHTGAUGE_HOOK_SILENT=true`
# (default) routes the skip notice to a side-channel log instead. Set
# `NIGHTGAUGE_HOOK_SILENT=false` to restore the old verbose behavior
# when debugging hooks.
#
# Side-channel log path: `${NIGHTGAUGE_HOOK_LOG:-$HOME/.nightgauge/hook-warnings.log}`.
# Documented as a contract in docs/STOP_HOOK_AUDIT.md.
#
# @see Issue #3234 — Stop hook hard-fails on missing binary in worktree mode.
# @see Issue #3262 — Residual stop-hook-error sources after PR #3234.
#
# Parity contract (#277): internal/doctor/binary_resolve.go's ResolveBinary()
# is the canonical Go-side implementation of this same cascade (used by
# `nightgauge doctor`'s binary self-check), and
# internal/doctor/binary_resolve_test.go pins the filesystem-based steps
# below (plus the step-3a shim) against this file's resolution order. If you change a step here,
# update binary_resolve.go and its parity test in the same PR.

NIGHTGAUGE_HOOK_ON_MISSING_BINARY="${NIGHTGAUGE_HOOK_ON_MISSING_BINARY:-skip}"
NIGHTGAUGE_HOOK_SILENT="${NIGHTGAUGE_HOOK_SILENT:-true}"
NIGHTGAUGE_HOOK_LOG="${NIGHTGAUGE_HOOK_LOG:-$HOME/.nightgauge/hook-warnings.log}"

# _log_to_side_channel appends a single timestamped line to the side-channel
# log, creating the parent directory on first use. Failures are swallowed —
# the log is best-effort diagnostic data, never a failure surface.
_log_to_side_channel() {
  local message="$1"
  local log_dir
  log_dir="$(dirname "$NIGHTGAUGE_HOOK_LOG")"
  mkdir -p "$log_dir" 2>/dev/null || return 0
  { printf '%s %s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "$message" >> "$NIGHTGAUGE_HOOK_LOG"; } 2>/dev/null || true
}

# _ng_message_already_last succeeds when the LAST line of the side-channel log
# already carries exactly this message (the timestamp _log_to_side_channel
# prepends contains no spaces, so stripping the first field leaves the message).
#
# The `[stale-binary]` condition is STANDING: a refused shim stays refused
# until the extension relinks it, and hooks.json fires 2-3
# guard.sh-sourcing wrappers per tool call — so an undeduped signal writes the
# same ~250-byte line thousands of times into an unrotated log, which is
# exactly the "noise, not signal" the healthy path is silent to avoid. One
# `tail` pays for that, and only on the already-diverging path; the healthy
# path never calls this.
_ng_message_already_last() {
  local message="$1"
  local last_line
  [ -f "$NIGHTGAUGE_HOOK_LOG" ] && [ -r "$NIGHTGAUGE_HOOK_LOG" ] || return 1
  last_line="$(tail -n 1 "$NIGHTGAUGE_HOOK_LOG" 2>/dev/null || true)"
  [ "${last_line#* }" = "$message" ]
}

# 0. Host-exported binary (#4029) — the skillRunner / Go auto-CLI host resolves
#    the binary authoritatively and exports it. Honored first so guard.sh and the
#    skill PREFLIGHT cascade resolve identically. Ignore a stale/non-exec value.
NIGHTGAUGE_BINARY="${NIGHTGAUGE_BIN:-}"
if [ -n "$NIGHTGAUGE_BINARY" ] && [ ! -x "$NIGHTGAUGE_BINARY" ]; then
  NIGHTGAUGE_BINARY=""
fi

# 1. PATH lookup
if [ -z "$NIGHTGAUGE_BINARY" ]; then
  NIGHTGAUGE_BINARY="$(command -v nightgauge 2>/dev/null || true)"
fi

# _ng_repo_bin_trusted succeeds when $1 is a verified Nightgauge core checkout
# holding an executable bin/nightgauge. Same rule as repoBinTrusted in
# internal/doctor/binary_resolve.go (#2758); callers test the setting first.
_ng_repo_bin_trusted() {
  local root="$1" origin
  [ -n "$root" ] && [ -x "$root/bin/nightgauge" ] && [ ! -d "$root/bin/nightgauge" ] || return 1
  grep -qx 'module github.com/nightgauge/nightgauge' "$root/go.mod" 2>/dev/null || return 1
  origin="$(git -C "$root" config --get remote.origin.url 2>/dev/null)" || return 1
  case "${origin%.git}" in
    git@github.com:nightgauge/nightgauge | https://github.com/nightgauge/nightgauge | \
      ssh://git@github.com/nightgauge/nightgauge) return 0 ;;
  esac
  return 1
}

# _ng_repo_opted_in succeeds when the repository holding the working directory
# opted in to Nightgauge: .nightgauge/config.yaml (or the legacy config.json
# the loader still reads) is a regular file at the git
# toplevel (the directory itself outside git) or at a worktree's canonical
# checkout. Same rule as RepoOptedIn in internal/hooks/optin.go (#2765); it
# lives here because the `gate` policy must decide without the binary.
_ng_repo_opted_in() {
  local top common
  top="$(git rev-parse --show-toplevel 2>/dev/null)" || top=""
  [ -n "$top" ] || top="$(pwd)"
  [ -f "$top/.nightgauge/config.yaml" ] || [ -f "$top/.nightgauge/config.json" ] && return 0
  common="$(git rev-parse --git-common-dir 2>/dev/null)" || return 1
  [ -n "$common" ] || return 1
  common="$(cd "$common/.." 2>/dev/null && pwd)" || return 1
  [ -f "$common/.nightgauge/config.yaml" ] || [ -f "$common/.nightgauge/config.json" ]
}

# 2-3. Same-repo build, then the canonical repo when invoked from a worktree
#      (`git rev-parse --git-common-dir` returns its .git). Development only.
if [ -z "$NIGHTGAUGE_BINARY" ] && [ "${NIGHTGAUGE_DEV_REPO_BIN:-}" = "1" ]; then
  REPO_ROOT="$(git rev-parse --show-toplevel 2>/dev/null || true)"
  if _ng_repo_bin_trusted "$REPO_ROOT"; then
    NIGHTGAUGE_BINARY="$REPO_ROOT/bin/nightgauge"
  else
    GIT_COMMON_DIR="$(git rev-parse --git-common-dir 2>/dev/null || true)"
    if [ -n "$GIT_COMMON_DIR" ]; then
      CANONICAL_REPO="$(cd "$GIT_COMMON_DIR/.." 2>/dev/null && pwd)"
      if _ng_repo_bin_trusted "$CANONICAL_REPO"; then
        NIGHTGAUGE_BINARY="$CANONICAL_REPO/bin/nightgauge"
      fi
    fi
  fi
fi

# Code-signature gate for step 3a (#2776, #3286). On Darwin the shim target
# runs only when codesign verifies it against this pinned requirement (Apple
# anchor, Developer ID intermediate and leaf, Nightgauge team). A bare --verify
# is not enough: an ad-hoc re-signed tampered binary passes it. The string
# equals shimCodeRequirement in internal/doctor/binary_resolve.go (parity
# test). Other platforms carry no platform signature, so selection is unchanged.
_ng_shim_requirement='anchor apple generic and certificate 1[field.1.2.840.113635.100.6.2.6] exists and certificate leaf[field.1.2.840.113635.100.6.1.13] exists and certificate leaf[subject.OU] = "RZJPN7Y7BG"'
_ng_shim_verified() {
  [ "$(uname -s 2>/dev/null)" = "Darwin" ] || return 0
  codesign --verify --strict "-R=$_ng_shim_requirement" "$1" >/dev/null 2>&1
}
# 3a. Per-user shim written by the extension on activation (#2765). Its
#     target (followed through symlinks, since the extension links the shim to
#     its bundle binary) must pass the signature gate (#3286); otherwise anyone
#     able to write the shim would choose the binary every hook runs.
_ng_shim_rejected=""
_ng_shim_target=""
_ng_shim="$HOME/.nightgauge/bin/nightgauge"
if [ -z "$NIGHTGAUGE_BINARY" ] && [ -f "$_ng_shim" ] && [ -x "$_ng_shim" ]; then
  # Bounded readlink loop: no readlink -f / realpath, which older macOS lacks.
  _ng_shim_target="$_ng_shim"
  _ng_shim_hops=0
  while [ -L "$_ng_shim_target" ]; do
    _ng_shim_hops=$((_ng_shim_hops + 1))
    if [ "$_ng_shim_hops" -gt 16 ]; then
      _ng_shim_target=""
      break
    fi
    _ng_shim_link="$(readlink "$_ng_shim_target" 2>/dev/null)" || _ng_shim_link=""
    if [ -z "$_ng_shim_link" ]; then
      _ng_shim_target=""
      break
    fi
    case "$_ng_shim_link" in
      /*) _ng_shim_target="$_ng_shim_link" ;;
      *) _ng_shim_target="${_ng_shim_target%/*}/$_ng_shim_link" ;;
    esac
  done
  if [ -z "$_ng_shim_target" ] || [ ! -f "$_ng_shim_target" ] || \
    [ ! -x "$_ng_shim_target" ]; then
    _ng_shim_rejected="its target could not be resolved"
  elif _ng_shim_verified "$_ng_shim_target"; then
    NIGHTGAUGE_BINARY="$_ng_shim"
  else
    _ng_shim_rejected="its code signature did not verify against the Nightgauge Developer ID requirement"
  fi
  unset _ng_shim_hops _ng_shim_link
fi

# 5. `go install` default location.
if [ -z "$NIGHTGAUGE_BINARY" ] && [ -x "$HOME/go/bin/nightgauge" ]; then
  NIGHTGAUGE_BINARY="$HOME/go/bin/nightgauge"
fi

# Shim rejection (#2776, #3286): reported after step 5, so the outcome names
# the rung that actually resolved, and before the missing-binary exit, so it is
# never lost. Side-channel log by default, stderr only under
# NIGHTGAUGE_HOOK_SILENT=false, never stdout (#354/#355, #3262); deduped
# against the log's last line because the condition is standing.
if [ -n "$_ng_shim_rejected" ]; then
  if [ -n "$NIGHTGAUGE_BINARY" ] && [ -x "$NIGHTGAUGE_BINARY" ]; then
    _ng_rejected_outcome="running $NIGHTGAUGE_BINARY"
  else
    _ng_rejected_outcome="no binary"
  fi
  _ng_rejected_message="[stale-binary] per-user shim $_ng_shim (target ${_ng_shim_target:-unresolved}) was not run: $_ng_shim_rejected; resolution fell through to $_ng_rejected_outcome"
  if [ "$NIGHTGAUGE_HOOK_SILENT" = "false" ]; then
    echo "$_ng_rejected_message" >&2
  elif ! _ng_message_already_last "$_ng_rejected_message"; then
    _log_to_side_channel "$_ng_rejected_message"
  fi
  unset _ng_rejected_outcome _ng_rejected_message
fi
unset _ng_shim _ng_shim_target _ng_shim_rejected _ng_shim_requirement

if [ -z "$NIGHTGAUGE_BINARY" ] || [ ! -x "$NIGHTGAUGE_BINARY" ]; then
  _ng_install_hint="Install it with 'go install github.com/nightgauge/nightgauge/cmd/nightgauge@latest', put it on PATH, or open a workspace with the Nightgauge extension, which links ~/.nightgauge/bin/nightgauge."
  case "$NIGHTGAUGE_HOOK_ON_MISSING_BINARY" in
    announce)
      # The one visible warning per session. A fixed string, so no JSON
      # escaping is needed; stdout only (#3262).
      printf '{"systemMessage":"Nightgauge: the nightgauge binary was not found, so the Nightgauge hooks are NOT enforcing their gates in this session. %s"}\n' "$_ng_install_hint"
      _log_to_side_channel "[hook-skipped] nightgauge binary not found — announced to the session"
      exit 0
      ;;
    gate)
      if _ng_repo_opted_in; then
        printf '{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"Nightgauge: this repository opted in (.nightgauge/config.yaml), but the nightgauge binary was not found, so its safety gate cannot run. %s"}}\n' "$_ng_install_hint"
        _log_to_side_channel "[hook-denied] nightgauge binary not found — gate denied the tool call in an opted-in repository"
        exit 0
      fi
      ;;
  esac
  unset _ng_install_hint

  # Graceful skip: route the diagnostic to the side-channel log
  # (silent default) or stderr (verbose mode). Stderr would surface to the
  # parent agent as a `stop-hook-error` notification (#3262) — the silent
  # path eliminates that noise while preserving the diagnostic for users who
  # debug hooks.
  if [ "$NIGHTGAUGE_HOOK_SILENT" = "false" ]; then
    echo "[hook-skipped] nightgauge binary not found — skipping non-blocking hook (#3234)" >&2
  else
    _log_to_side_channel "[hook-skipped] nightgauge binary not found — skipping non-blocking hook"
  fi
  exit 0
fi

export NIGHTGAUGE_BINARY

# Per-repo GitHub token resolution.
#
# Export GH_TOKEN/GITHUB_TOKEN for the *current repo* so every `gh` call made by
# this hook's shell authenticates as that repo's configured user instead of the
# machine-global `gh auth` active account. `nightgauge forge auth token`
# resolves per-repo (config github_auth.token → github_user-scoped `gh auth token
# --user <github_user>`, which is authoritative over ambient env), so two
# workspaces owned by different GitHub users each get their own token without any
# PAT stored on disk. GH_TOKEN has the highest precedence in the gh CLI
# (GH_TOKEN > GITHUB_TOKEN > keyring/active account).
#
# Authority rule (#4068): for a repo that declares a per-repo identity
# (github_user), that identity is AUTHORITATIVE over the ambient env. An ambient
# (wrong-user) GH_TOKEN — injected by a runner whose active account is the wrong
# user — would otherwise silently shadow the configured identity (the
# Acme-Community → octocat bug). So for a CONFIGURED-IDENTITY repo we
# resolve EVEN WHEN GH_TOKEN is already set, with the ambient GH_TOKEN/GITHUB_TOKEN
# STRIPPED from the resolver's env so the binary reads the keyring entry for the
# configured user, not the shadowing ambient token; when the resolved token
# DIFFERS from the ambient one we override GH_TOKEN/GITHUB_TOKEN.
#
# `forge auth token --identity-only` emits a token ONLY when the repo configures
# a github_user, and prints NOTHING otherwise. That keeps the inverse promise:
# for a repo with NO configured identity (the common single-identity / CI case)
# the resolver returns empty and we leave a correctly-injected ambient token
# untouched — never clobbering it with the machine's default gh account.
#
# Fail-safe by construction:
#   - No configured identity → empty output → ambient value preserved unchanged.
#   - Never fails the hook: resolution errors are swallowed, the ambient token
#     (if any) is preserved, and the hook continues.
# @see forge auth token --identity-only / forge auth assert; docs/CONFIGURATION.md
_ib_repo_token="$(env -u GH_TOKEN -u GITHUB_TOKEN "$NIGHTGAUGE_BINARY" forge auth token --identity-only 2>/dev/null || true)"
if [ -n "$_ib_repo_token" ] && [ "$_ib_repo_token" != "${GH_TOKEN:-}" ]; then
  export GH_TOKEN="$_ib_repo_token"
  export GITHUB_TOKEN="$_ib_repo_token"
fi
unset _ib_repo_token
