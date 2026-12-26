#!/usr/bin/env bash
#
# test-state-backstop.sh — regression suite for scripts/state-backstop.sh
# (#2311), the gate's check that a run left ~/.nightgauge and the default
# machine-state directory alone.
#
# Every arm runs against a fake HOME under mktemp, never the real one, and is
# paired: an untouched tree passes, and each damage the backstop exists for
# fails naming the path.
#
#   1. Nothing changed                                  → 0.
#   2. A legacy file removed                            → 1, names it.
#   3. A legacy file's bytes changed                    → 1, names it "changed".
#   4. A file added to the legacy root                  → 1, names it.
#   5. A STATE path removed                             → 1, names it.
#   6. A STATE path added                               → 0, reported as information.
#   7. The STATE directory removed                      → 1.
#   8. No legacy root and no STATE, before and after    → 0.
#   9. A change inside a pipeline worktree's checkout is below the depth
#      limit and is not walked                          → 0.
#  10. Changes under the legacy root's state/ are STATE's rules, not the
#      legacy root's: an added file there passes (macOS layout only).
#  11. Overrides are ignored: NIGHTGAUGE_STATE_HOME pointed elsewhere does not
#      move the watched STATE.
#  12. A changed file is still named "changed", not "removed", when the added
#      list runs to most of a megabyte, and this suite's own matcher still
#      finds that line in the output that size (#2360). Deterministic: no
#      load needed.
#  13-17. Agent homes (#2935): untouched → 0; a changed file under each of
#      ~/.codex/skills, ~/.grok/skills, ~/.config/opencode (skills, the
#      _shared/ includes, plugins/nightgauge/), ~/.claude/plugins → 1 named
#      "changed"; a skill added under ~/.codex/skills → 1 named;
#      an agent root absent before and after → 0; one removed → 1; a
#      nightgauge plugin entry re-pointed → 1; the agents' own writes (store/,
#      .system/, node_modules/, timestamps) → 0; a re-sync through a
#      symlinked agent home → 1; an agent home created mid-run holding only
#      the agent's own files → 0; a leak through an exported CODEX_HOME → 1.
#  18-22. Pipeline worktree removals (#2701): a worktree the pipeline's cleanup
#      recorded in worktrees/<hash>/.removed-worktrees during the run → 0,
#      listed as information; one removed with no ledger line → 1; a ledger
#      line far older than the snapshot → 1; a line naming another worktree → 1;
#      a recorded worktree plus an unrelated STATE path removed → 1, naming
#      only the unrelated path as failing.
#  23. A .DS_Store Finder writes into the legacy root or STATE → 0; one beside
#      a real leak does not cover it → 1 (#3081).
#  24-25. A live daemon's worktree churn (#2611): a ledgered worktree removal
#      with its serve claims, worktrees and claims added, a lock created and
#      deleted inside the run → 0; a worktree's claim removed with no ledger
#      line → 1 (#3081).
#  26-27. A ledger the writer compacted in place during the run (#2979): its
#      stale lines trimmed and a current line naming the worktree appended
#      → 0, listed; a compacted ledger naming only another worktree → 1.
#  28-37. Attention cards a live daemon pruned (#3891, #3903): a card
#      removed with a .pruned-cards line at or after the start → 0, listed;
#      no ledger, a ledger line older than the start, or one naming another
#      card → 1; a card with a 2020 mtime and no ledger → 1 (no mtime
#      excuse); a ledgered card plus an unrelated STATE path removed → 1,
#      naming only the unrelated path; the attention/<hash>/ directory, a
#      ledgered non-card file, the ledger itself, or a card ledgered only in
#      a sibling store removed → 1; the
#      script's ledger name equals PruneLedgerName in
#      internal/attention/store.go.
#  38-44. A removal already under way when the snapshot was taken (#4327),
#      each epoch counted from the recorded start: a worktree's line 2 or
#      300 seconds before it, or 1 after → 0, listed; 301 before, or 2 before
#      naming another worktree → 1; one 2 before with serve claims → 0, the
#      claims listed; an attention card's line 2 before → 1 (worktrees only).
#  45. A snapshot with no recorded start excuses no worktree → 1.
#
# Run: bash scripts/test-state-backstop.sh
# Also run by scripts/ci-local.sh.
set -uo pipefail

REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
BACKSTOP="$REPO_ROOT/scripts/state-backstop.sh"
PASS=0
FAIL=0
TMP="$(mktemp -d "${TMPDIR:-/tmp}/test-state-backstop.XXXXXX")"
trap 'rm -rf "$TMP"' EXIT

case "$(uname -s)" in
  Linux) STATE_REL=".local/state/nightgauge" ;;
  MINGW* | MSYS* | CYGWIN*) echo "skip: Windows layout is not exercised here"; exit 0 ;;
  *) STATE_REL=".nightgauge/state" ;;
esac

ok() { PASS=$((PASS + 1)); echo "  ✓ $1"; }
bad() { FAIL=$((FAIL + 1)); echo "  ✗ $1"; [ -n "${2:-}" ] && printf '%s\n' "$2" | sed 's/^/      | /'; }

# fixture <name>: a fake HOME with legacy data and a populated STATE.
fixture() {
  local home="$TMP/$1"
  mkdir -p "$home/.nightgauge/usage" "$home/$STATE_REL/serve" "$home/$STATE_REL/worktrees/abc/checkout/deep/er"
  printf 'x\n' >"$home/.nightgauge/usage/x"
  printf 'legacy-id\n' >"$home/.nightgauge/machine-id"
  printf 'claim\n' >"$home/$STATE_REL/serve/claim-1.json"
  printf 'id\n' >"$home/$STATE_REL/machine-id"
  local d
  for d in .codex/skills .grok/skills .config/opencode/skills; do
    mkdir -p "$home/$d/nightgauge-x"
    printf 'skill\n' >"$home/$d/nightgauge-x/SKILL.md"
  done
  mkdir -p "$home/.codex/skills/_shared" "$home/.config/opencode/skills/_shared" \
    "$home/.config/opencode/plugins/nightgauge"
  printf 'inc\n' >"$home/.codex/skills/_shared/inc.md"
  printf 'inc\n' >"$home/.config/opencode/skills/_shared/inc.md"
  printf 'lib\n' >"$home/.config/opencode/plugins/nightgauge/lib.js"
  mkdir -p "$home/.claude/plugins"
  printf '{"version":2,"plugins":{"nightgauge@ng":[{"scope":"user","version":"1.0.0","lastUpdated":"t0"}]}}\n' \
    >"$home/.claude/plugins/installed_plugins.json"
  printf '%s\n' "$home"
}

# run_arm <home> <mutation> : snapshot, mutate, compare. Echoes output; returns rc.
run_arm() {
  local home="$1" mutation="$2"
  # An operator's exported agent-home overrides are watched too; keep them
  # out of the arms, except the one ARM_CODEX_HOME sets.
  unset GROK_HOME XDG_CONFIG_HOME CLAUDE_CONFIG_DIR
  if [ -n "${ARM_CODEX_HOME:-}" ]; then export CODEX_HOME="$ARM_CODEX_HOME"; else unset CODEX_HOME; fi
  HOME="$home" NIGHTGAUGE_STATE_HOME="${ARM_STATE_OVERRIDE:-}" bash "$BACKSTOP" snapshot "$home.before" || return 2
  (cd "$home" && eval "$mutation")
  HOME="$home" bash "$BACKSTOP" snapshot "$home.after" || return 2
  HOME="$home" bash "$BACKSTOP" compare "$home.before" "$home.after"
}

# names <output> <text>: the output contains the text. A here-string, never
# `printf | grep -q`: under pipefail, grep -q exiting at its match SIGPIPEs a
# writer that is still writing, and a line that is there reads as missing.
# That failed this suite once under load (#2360); arm 12 makes it certain.
names() { grep -qF -- "$2" <<<"$1"; }

expect() { # expect <label> <want-rc> <grep-or-empty> <home> <mutation>
  local label="$1" want="$2" pattern="$3" out rc
  out="$(run_arm "$4" "$5" 2>&1)"
  rc=$?
  if [ "$rc" -ne "$want" ]; then
    bad "$label (exit $rc, want $want)" "$out"
  elif [ -n "$pattern" ] && ! names "$out" "$pattern"; then
    bad "$label (output does not name: $pattern)" "$out"
  else
    ok "$label"
  fi
}

echo "state-backstop.sh"
h="$(fixture unchanged)"
expect "an untouched tree passes" 0 "as the run found them" "$h" ":"

h="$(fixture legacy-removed)"
expect "a removed legacy file fails, named" 1 "removed: $h/.nightgauge/usage/x" "$h" "rm .nightgauge/usage/x"

h="$(fixture legacy-changed)"
expect "a changed legacy file fails, named" 1 "changed: $h/.nightgauge/machine-id" "$h" "printf 'other\n' > .nightgauge/machine-id"

h="$(fixture legacy-added)"
expect "a file added to the legacy root fails, named" 1 "added:   $h/.nightgauge/usage/y" "$h" "printf 'y\n' > .nightgauge/usage/y"

h="$(fixture state-removed)"
expect "a removed STATE path fails, named" 1 "removed: $h/$STATE_REL/serve/claim-1.json" "$h" "rm $STATE_REL/serve/claim-1.json"

h="$(fixture state-added)"
expect "an added STATE path passes, reported" 0 "added:   $h/$STATE_REL/serve/claim-2.json" "$h" "printf 'c\n' > $STATE_REL/serve/claim-2.json"

h="$(fixture state-gone)"
expect "a removed STATE directory fails" 1 "removed the machine-state directory" "$h" "rm -rf $STATE_REL"

h="$TMP/empty"
mkdir -p "$h"
expect "no legacy root and no STATE passes" 0 "as the run found them" "$h" ":"

h="$(fixture deep)"
expect "a change below the depth limit (a worktree checkout) is not walked" 0 "" "$h" "rm -rf $STATE_REL/worktrees/abc/checkout/deep"

if [ "$STATE_REL" = ".nightgauge/state" ]; then
  h="$(fixture legacy-state)"
  expect "the legacy root's state/ follows STATE's rules" 0 "" "$h" "printf 'n\n' > $STATE_REL/new.json"
fi

h="$(fixture override)"
ARM_STATE_OVERRIDE="$TMP/elsewhere"
expect "an override does not move the watched STATE" 1 "removed: $h/$STATE_REL/machine-id" "$h" "rm $STATE_REL/machine-id"
unset ARM_STATE_OVERRIDE

for f in .codex/skills/nightgauge-x/SKILL.md .grok/skills/nightgauge-x/SKILL.md \
  .config/opencode/skills/nightgauge-x/SKILL.md .codex/skills/_shared/inc.md \
  .config/opencode/skills/_shared/inc.md .config/opencode/plugins/nightgauge/lib.js; do
  h="$(fixture "agent-changed-${f//\//_}")"
  expect "a changed file under an agent home fails, named: $f" 1 "changed: $h/$f" "$h" "printf 'synced\n' > $f"
done

h="$(fixture agent-claude-version)"
expect "a re-pointed nightgauge plugin version fails, named" 1 \
  "changed: $h/.claude/plugins/installed_plugins.json#nightgauge@ng" "$h" \
  "sed -i.bak 's/1.0.0/9.9.9/' .claude/plugins/installed_plugins.json"

# Claude Code and Codex rewrite their own files whenever a session starts;
# a pipeline slot starts one while the gate runs. None of it is Nightgauge's.
h="$(fixture agent-tool-owned)"
expect "writes the agents make to their own files pass" 0 "as the run found them" "$h" \
  "mkdir -p .claude/plugins/store .codex/skills/.system/x .config/opencode/node_modules && \
   printf x > .claude/plugins/store/a.json && printf x > .codex/skills/.system/x/SKILL.md && \
   printf x > .config/opencode/node_modules/m.js && printf x > .codex/skills/my-own/SKILL.md 2>/dev/null; \
   sed -i.bak 's/t0/t1/' .claude/plugins/installed_plugins.json && rm .claude/plugins/installed_plugins.json.bak"

# A dotfiles setup links an agent home from elsewhere; a re-sync through the
# link must still fail.
h="$(fixture agent-symlinked)"
mv "$h/.config/opencode" "$TMP/opencode-dotfiles-$$"
ln -s "$TMP/opencode-dotfiles-$$" "$h/.config/opencode"
expect "a re-sync through a symlinked agent home fails, named" 1 \
  "changed: $h/.config/opencode/skills/nightgauge-x/SKILL.md" "$h" \
  "printf 'synced\\n' > .config/opencode/skills/nightgauge-x/SKILL.md"

# An exported CODEX_HOME is the operator's real install: a leak there fails.
h="$(fixture agent-override)"
mkdir -p "$TMP/codex-override-$$/skills/nightgauge-x"
printf 'skill\n' >"$TMP/codex-override-$$/skills/nightgauge-x/SKILL.md"
ARM_CODEX_HOME="$TMP/codex-override-$$"
expect "a leak through an exported CODEX_HOME fails, named" 1 \
  "changed: $TMP/codex-override-$$/skills/nightgauge-x/SKILL.md" "$h" \
  "printf 'synced\\n' > $TMP/codex-override-$$/skills/nightgauge-x/SKILL.md"
unset ARM_CODEX_HOME

# An agent creating its home mid-run for its own files is not a leak.
h="$(fixture agent-created-own)"
rm -rf "$h/.codex" "$h/.claude"
expect "an agent home created mid-run with only the agent's files passes" 0 "as the run found them" "$h" \
  "mkdir -p .codex/skills/.system/x .claude/plugins && printf x > .codex/skills/.system/x/SKILL.md && \
   printf '{\"plugins\":{}}' > .claude/plugins/installed_plugins.json"

h="$(fixture agent-untouched)"
expect "untouched agent homes pass, named in the success line" 0 "$h/.claude/plugins are as the run found them" "$h" ":"

h="$(fixture agent-added)"
expect "a skill added under ~/.codex/skills fails, named" 1 "added:   $h/.codex/skills/nightgauge-y" "$h" "mkdir .codex/skills/nightgauge-y"

h="$(fixture agent-absent)"
rm -rf "$h/.grok"
expect "an agent home absent before and after passes" 0 "as the run found them" "$h" ":"

h="$(fixture agent-gone)"
expect "a removed agent home fails" 1 "the directory itself is gone" "$h" "rm -rf .grok/skills"

# 18-22 (#2701). A concurrent run's cleanup removes its own worktree mid-gate,
# recording it first in the base's removal ledger; nothing else is excused.
L="$STATE_REL/worktrees/abc/.removed-worktrees"
wt() { mkdir -p "$1/$STATE_REL/worktrees/abc/repo-issue-1" "$1/$STATE_REL/worktrees/abc/repo-issue-2"; }
h="$(fixture wt-marked)"; wt "$h"
expect "a worktree the pipeline recorded removing passes, listed" 0 \
  "    removed: $h/$STATE_REL/worktrees/abc/repo-issue-1" "$h" \
  "printf '%s\\trepo-issue-1\\n' \"\$(date +%s)\" >> $L; rm -rf $STATE_REL/worktrees/abc/repo-issue-1"
h="$(fixture wt-unmarked)"; wt "$h"
expect "a worktree removed with no ledger line fails, named" 1 \
  "removed: $h/$STATE_REL/worktrees/abc/repo-issue-1" "$h" "rm -rf $STATE_REL/worktrees/abc/repo-issue-1"
h="$(fixture wt-stale)"; wt "$h"
expect "a ledger line far older than the snapshot fails" 1 \
  "removed: $h/$STATE_REL/worktrees/abc/repo-issue-1" "$h" \
  "printf '100\\trepo-issue-1\\n' >> $L; rm -rf $STATE_REL/worktrees/abc/repo-issue-1"
h="$(fixture wt-other)"; wt "$h"
expect "a ledger line naming another worktree fails" 1 \
  "removed: $h/$STATE_REL/worktrees/abc/repo-issue-1" "$h" \
  "printf '%s\\trepo-issue-2\\n' \"\$(date +%s)\" >> $L; rm -rf $STATE_REL/worktrees/abc/repo-issue-1"
h="$(fixture wt-mixed)"; wt "$h"
out="$(run_arm "$h" "printf '%s\\trepo-issue-1\\n' \"\$(date +%s)\" >> $L; rm -rf $STATE_REL/worktrees/abc/repo-issue-1; rm $STATE_REL/serve/claim-1.json" 2>&1)"
rc=$?
fails="$(sed -n '/removed paths from/,/^  (information)/p' <<<"$out")"
if [ "$rc" -ne 1 ]; then
  bad "a recorded worktree plus an unrelated removal fails (exit $rc, want 1)" "$out"
elif ! names "$fails" "removed: $h/$STATE_REL/serve/claim-1.json" || names "$fails" "repo-issue-1"; then
  bad "a recorded worktree plus an unrelated removal names only the unrelated path as failing" "$out"
else
  ok "a recorded worktree plus an unrelated removal fails, naming only the unrelated path"
fi

# 26-27 (#2979). The backstop reading a ledger rewritten in place: the path
# persists while its old lines go (the writers' compaction, imitated here).
ledger_full() { wt "$1"; for _ in $(seq 1 200); do printf '100\trepo-issue-1\n'; done > "$1/$L"; }
h="$(fixture wt-compacted)"; ledger_full "$h"
expect "a worktree recorded in a ledger compacted in place passes, listed" 0 \
  "    removed: $h/$STATE_REL/worktrees/abc/repo-issue-1" "$h" \
  "printf '100\\trepo-issue-1\\n%s\\trepo-issue-1\\n' \"\$(date +%s)\" > $L; rm -rf $STATE_REL/worktrees/abc/repo-issue-1"
h="$(fixture wt-compacted-other)"; ledger_full "$h"
expect "a compacted ledger naming only another worktree fails" 1 \
  "removed: $h/$STATE_REL/worktrees/abc/repo-issue-1" "$h" \
  "printf '%s\\trepo-issue-2\\n' \"\$(date +%s)\" > $L; rm -rf $STATE_REL/worktrees/abc/repo-issue-1"

# 28-37 (#3891, #3903). A live daemon's PruneTerminal records each card it
# deletes in attention/<hash>/.pruned-cards; only a ledgered card is excused.
A="$STATE_REL/attention/h1"
P="$A/.pruned-cards"
card() { mkdir -p "$1/$A"; printf '{}' >"$1/$A/dr_old.json"; touch -t 202001010000 "$1/$A/dr_old.json"
  printf '{}' >"$1/$A/dr_new.json"; printf 'j\n' >"$1/$A/journal.jsonl"; }
prune() { printf "printf '%%s\\\\t%s\\\\n' \"\$(date +%%s)\" >> %s; rm %s" "$1" "$P" "$A/$1"; }
h="$(fixture att-ledgered)"; card "$h"
expect "a ledgered attention card removed passes, listed" 0 \
  "    removed: $h/$A/dr_new.json" "$h" "$(prune dr_new.json)"
h="$(fixture att-noledger)"; card "$h"
expect "an attention card removed with no ledger fails, named" 1 "removed: $h/$A/dr_new.json" "$h" "rm $A/dr_new.json"
h="$(fixture att-stale)"; card "$h"; printf '1000\tdr_new.json\n' >"$h/$P"
expect "a card ledgered before the start fails, named" 1 "removed: $h/$A/dr_new.json" "$h" "rm $A/dr_new.json"
h="$(fixture att-other)"; card "$h"
expect "a ledger line naming another card fails, named" 1 "removed: $h/$A/dr_new.json" "$h" \
  "printf '%s\\tdr_x.json\\n' \"\$(date +%s)\" >> $P; rm $A/dr_new.json"
h="$(fixture att-old-mtime)"; card "$h"
expect "a card with an old mtime and no ledger fails, named" 1 "removed: $h/$A/dr_old.json" "$h" "rm $A/dr_old.json"
h="$(fixture att-mixed)"; card "$h"
out="$(run_arm "$h" "$(prune dr_new.json); rm $STATE_REL/serve/claim-1.json" 2>&1)"
rc=$?
fails="$(sed -n '/removed paths from/,/^  (information)/p' <<<"$out")"
if [ "$rc" -ne 1 ]; then
  bad "a ledgered card plus an unrelated removal fails (exit $rc, want 1)" "$out"
elif ! names "$fails" "removed: $h/$STATE_REL/serve/claim-1.json" || names "$fails" "dr_new.json"; then
  bad "a ledgered card plus an unrelated removal names only the unrelated path as failing" "$out"
else
  ok "a ledgered card plus an unrelated removal fails, naming only the unrelated path"
fi
h="$(fixture att-dir)"; card "$h"
out="$(run_arm "$h" "rm -rf $A" 2>&1)"
rc=$?
fails="$(sed -n '/removed paths from/,/^  (information)/p' <<<"$out")"
if [ "$rc" -ne 1 ] || ! grep -qxF -- "    removed: $h/$A" <<<"$fails"; then
  bad "the attention/<hash>/ directory removed fails, named (exit $rc)" "$out"
else
  ok "the attention/<hash>/ directory removed fails, named"
fi
h="$(fixture att-noncard)"; card "$h"
expect "a ledgered non-card file under attention/ removed fails, named" 1 \
  "removed: $h/$A/journal.jsonl" "$h" "$(prune journal.jsonl)"
h="$(fixture att-ledger-gone)"; card "$h"; printf '1000\tdr_x.json\n' >"$h/$P"
expect "the prune ledger itself removed fails, named" 1 "removed: $h/$P" "$h" "rm $P"
h="$(fixture att-sibling)"; card "$h"; mkdir -p "$h/$STATE_REL/attention/h2"
expect "a card ledgered only in a sibling store fails, named" 1 "removed: $h/$A/dr_new.json" "$h" \
  "printf '%s\\tdr_new.json\\n' \"\$(date +%s)\" >> $STATE_REL/attention/h2/.pruned-cards; rm $A/dr_new.json"
# shellcheck disable=SC2016 # a literal pattern
if grep -q 'const PruneLedgerName = "\.pruned-cards"' "$REPO_ROOT/internal/attention/store.go" &&
  grep -q '/\.pruned-cards"$' "$BACKSTOP"; then
  ok "the backstop's prune ledger name matches PruneLedgerName"
else
  bad "the backstop's prune ledger name drifted from PruneLedgerName in internal/attention/store.go"
fi

# 23 (#3081). macOS Finder writes .DS_Store into any directory it shows,
# the legacy root included. That is the operator's file browser, not a leak.
h="$(fixture ds-store)"
expect "a .DS_Store Finder writes during the run passes" 0 "as the run found them" "$h" \
  "printf 'f' > .nightgauge/.DS_Store; printf 'f' > .nightgauge/usage/.DS_Store; printf 'f' > $STATE_REL/.DS_Store"
h="$(fixture ds-store-cover)"
expect "a .DS_Store does not cover a real leak beside it" 1 "added:   $h/.nightgauge/usage/y" "$h" \
  "printf 'f' > .nightgauge/.DS_Store; printf 'y\n' > .nightgauge/usage/y"

# 24-25 (#3081, the #2611 shape). A live daemon churns worktrees while the
# gate runs: it removes a worktree through the ledgered cleanup, and the serve
# daemon that served that worktree exits with it, taking its claims; it adds
# new worktrees and serve claims; and it creates and deletes a lock inside the
# run. All of that passes. A claim of a root nobody recorded removing fails.
claim_key() { local p="$1/$STATE_REL/worktrees/abc/$2"; printf '%s' "${p//\//\~}"; }
wtc() { wt "$1"; local k; k="$(claim_key "$1" repo-issue-1)"
  printf 'c\n' >"$1/$STATE_REL/serve/$k.json"; : >"$1/$STATE_REL/serve/$k.lock"; }
h="$(fixture wt-churn)"; wtc "$h"; k1="$(claim_key "$h" repo-issue-1)"; k3="$(claim_key "$h" repo-issue-3)"
expect "a daemon's worktree churn during the run passes (#2611)" 0 \
  "    removed: $h/$STATE_REL/serve/$k1.lock" "$h" \
  "printf '%s\\trepo-issue-1\\n' \"\$(date +%s)\" >> $L; rm -rf $STATE_REL/worktrees/abc/repo-issue-1; \
   rm $STATE_REL/serve/$k1.json $STATE_REL/serve/$k1.lock; \
   mkdir -p $STATE_REL/worktrees/abc/repo-issue-3 $STATE_REL/worktrees/def/repo-issue-4; \
   : > $STATE_REL/serve/$k3.lock; : > $STATE_REL/serve/transient.lock; rm $STATE_REL/serve/transient.lock"
h="$(fixture wt-claim-unmarked)"; wtc "$h"; k1="$(claim_key "$h" repo-issue-1)"
expect "a worktree's serve claim removed with no ledger line fails, named" 1 \
  "removed: $h/$STATE_REL/serve/$k1.lock" "$h" "rm $STATE_REL/serve/$k1.lock"

# 38-44 (#4327). The pipeline records a removal, then deletes the checkout,
# which takes seconds. A snapshot taken in between lists the worktree, so its
# line may be up to 300 seconds older than the start. The epochs count from
# the start the snapshot recorded, not the clock, so load cannot move them.
# ledgered_at <home> <offset> <name> <ledger>: a mutation appending the line.
ledgered_at() {
  printf "printf '%%s\\\\t%s\\\\n' \"\$((\$(cat '%s.before/started') + %s))\" >> %s" "$3" "$1" "$2" "$4"
}
W1="$STATE_REL/worktrees/abc/repo-issue-1"
for arm in "-2 0" "-300 0" "-301 1" "1 0"; do
  off="${arm% *}"
  want="${arm#* }"
  verdict="passes, listed"
  [ "$want" -eq 1 ] && verdict="fails, named"
  h="$(fixture "wt-window$off")"; wt "$h"
  expect "a worktree ledgered ${off}s from the start $verdict" "$want" "    removed: $h/$W1" "$h" \
    "$(ledgered_at "$h" "$off" repo-issue-1 "$L"); rm -rf $W1"
done
h="$(fixture wt-window-other)"; wt "$h"
expect "a line 2s before the start naming another worktree fails, named" 1 "removed: $h/$W1" "$h" \
  "$(ledgered_at "$h" -2 repo-issue-2 "$L"); rm -rf $W1"
h="$(fixture wt-window-claims)"; wtc "$h"; k1="$(claim_key "$h" repo-issue-1)"
expect "the serve claims of a worktree ledgered 2s before the start pass, listed" 0 \
  "    removed: $h/$STATE_REL/serve/$k1.lock" "$h" \
  "$(ledgered_at "$h" -2 repo-issue-1 "$L"); rm -rf $W1; rm $STATE_REL/serve/$k1.json $STATE_REL/serve/$k1.lock"
h="$(fixture att-window)"; card "$h"
expect "a card ledgered 2s before the start fails, named" 1 "removed: $h/$A/dr_new.json" "$h" \
  "$(ledgered_at "$h" -2 dr_new.json "$P"); rm $A/dr_new.json"

# 45. With no start to count from, any line ever written would be in the window.
h="$(fixture wt-no-start)"; wt "$h"
expect "a ledgered worktree fails when the snapshot recorded no start, named" 1 "removed: $h/$W1" "$h" \
  "$(ledgered_at "$h" 1 repo-issue-1 "$L"); : > '$h.before/started'; rm -rf $W1"

# 12 (#2360). compare() asked "is this removed path also added?" by piping the
# added list into grep -q under pipefail. With a list this size, grep matches
# the first line and exits while the writer still has over half a megabyte
# to go, the writer dies of SIGPIPE, and the changed file was reported
# removed: every time, on any machine. The snapshot lists are written
# directly, 6,000 added entries standing in for a mass leak, so the arm costs
# nothing to set up. The output is as large, so `names` (expect's matcher) is
# held to the same standard: its needle is on the second line.
big="$TMP/large"
legacy="$big/home/.nightgauge"
mkdir -p "$big/before" "$big/after"
printf '%s\n' "$legacy" >"$big/before/legacy.root"
printf '%s\n' "$big/home/$STATE_REL" >"$big/before/state.root"
echo ABSENT >"$big/before/state.list"
echo ABSENT >"$big/after/state.list"
printf 'a-changed\tfile:1111\n' >"$big/before/legacy.list"
LC_ALL=C awk 'BEGIN {
  print "a-changed\tfile:2222"
  for (i = 1; i <= 6000; i++) printf "usage/leaked-%05d-%s\tfile:3333\n", i, "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"
}' >"$big/after/legacy.list"
out="$(bash "$BACKSTOP" compare "$big/before" "$big/after" 2>&1)"
rc=$?
if [ "$rc" -ne 1 ]; then
  bad "a large added list: a changed file still fails (exit $rc, want 1)" "${out:0:400}"
elif ! names "$out" "changed: $legacy/a-changed"; then
  bad "a large added list: the changed file is named changed (output does not name it)" "${out:0:400}"
elif names "$out" "removed: $legacy/a-changed"; then
  bad "a large added list: the changed file is named changed, not removed" "${out:0:400}"
else
  ok "a large added list: a changed file is named changed, not removed (#2360)"
fi

echo ""
echo "$PASS passed, $FAIL failed"
[ "$FAIL" -eq 0 ]
