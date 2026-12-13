#!/usr/bin/env bash
# shellcheck disable=SC2015,SC2016 # pass/fail one-liners; literal backticks in fixtures
#
# test-check-doc-script-refs.sh — regression suite for
# scripts/check-doc-script-refs.sh (#3780).
#
# Each case builds a hermetic git repository and points the guard at it through
# CHECK_DOC_SCRIPT_REFS_ROOT and CHECK_DOC_SCRIPT_REFS_ALLOWLIST. The last case
# runs the guard on the real tree.
#
# Exit codes: 0 every case passed; 1 a case failed; 2 a case could not be set up
# (HARNESS ERROR).
set -uo pipefail

REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
GUARD="$REPO_ROOT/scripts/check-doc-script-refs.sh"
WORK="$(mktemp -d)" || { echo "HARNESS ERROR: mktemp failed"; exit 2; }
trap 'rm -rf "$WORK"' EXIT

fails=0
pass() { echo "PASS: $1"; }
fail() { echo "FAIL: $1"; fails=$((fails + 1)); }
harness() { echo "HARNESS ERROR: $1"; exit 2; }

# new_repo NAME ALLOWLIST-CONTENT — creates $WORK/NAME with a commit of every
# file written under it by the caller after this returns (see commit_repo).
new_repo() {
  local d="$WORK/$1"
  mkdir -p "$d" && git -C "$d" init -q || harness "git init $1"
  printf '%s\n' "$2" >"$d/allow.txt" || harness "write allowlist $1"
}
commit_repo() {
  local d="$WORK/$1"
  git -C "$d" add -A && git -C "$d" -c user.name=t -c user.email=t@t \
    commit -qm fixture || harness "git commit $1"
}
run_guard() { # NAME [ALLOWLIST-PATH]
  CHECK_DOC_SCRIPT_REFS_ROOT="$WORK/$1" \
    CHECK_DOC_SCRIPT_REFS_ALLOWLIST="${2:-$WORK/$1/allow.txt}" \
    bash "$GUARD" 2>"$WORK/$1.err" >/dev/null
}

# 1. Dangling scripts/ and docker/ paths fail, naming the file and line; an
#    untracked file is not checked. A `myscripts/` token is not a scripts/
#    citation, but it is a path-like *.sh citation (#3944).
new_repo dangling ''
printf '%s\n' 'Intro.' 'Run `scripts/missing.sh` first.' 'Then `docker/gone.sh`.' \
  'Path-like: `myscripts/missing.sh`.' >"$WORK/dangling/README.md" || harness "write"
commit_repo dangling
echo '`scripts/untracked.sh`' >"$WORK/dangling/UNTRACKED.md" || harness "write"
run_guard dangling; rc=$?
if [ "$rc" = 1 ] && grep -q 'README.md:2: cites missing scripts/missing.sh' "$WORK/dangling.err" \
  && grep -q 'README.md:3: cites missing docker/gone.sh' "$WORK/dangling.err" \
  && grep -q 'README.md:4: cites missing myscripts/missing.sh' "$WORK/dangling.err" \
  && ! grep -q 'untracked' "$WORK/dangling.err" \
  && [ "$(grep -c '^VIOLATION' "$WORK/dangling.err")" = 3 ]; then
  pass "dangling path fails"
else fail "dangling path fails (rc=$rc: $(cat "$WORK/dangling.err"))"; fi

# 2. An existing script and an allowlisted path pass; URLs are ignored.
new_repo clean 'nightgauge-internal/scripts/*  # sibling repo'
mkdir -p "$WORK/clean/scripts/lib" "$WORK/clean/docs/sub" \
  && touch "$WORK/clean/scripts/real.sh" "$WORK/clean/scripts/lib/a.sh" \
  || harness "fixture clean"
printf '%s\n' 'Nested doc cites `scripts/real.sh` from the root.' \
  'And `../../scripts/real.sh`, `../scripts/real.sh` and the directory `scripts/lib`.' \
  >"$WORK/clean/docs/sub/X.md" || harness "write"
cat >"$WORK/clean/README.md" <<'MD'
Use `./scripts/real.sh` and `nightgauge-internal/scripts/branch-cleanup.sh`.
See https://example.com/scripts/nowhere.sh for more.
MD
[ -s "$WORK/clean/README.md" ] || harness "write"
commit_repo clean
run_guard clean; rc=$?
[ "$rc" = 0 ] && pass "existing and allowlisted paths pass" \
  || fail "existing and allowlisted paths pass (rc=$rc: $(cat "$WORK/clean.err"))"

# 2b. A target that exists only on disk — gitignored, untracked, or a directory
#     holding only untracked files — fails, as in CI's clean checkout (#3936).
new_repo ondisk ''
printf '%s\n' 'Run `scripts/ignored.sh`.' 'Run `scripts/untracked.sh`.' \
  'Open `scripts/onlyuntracked`.' >"$WORK/ondisk/README.md" || harness "write"
echo 'scripts/ignored.sh' >"$WORK/ondisk/.gitignore" || harness "write"
commit_repo ondisk
mkdir -p "$WORK/ondisk/scripts/onlyuntracked" \
  && touch "$WORK/ondisk/scripts/ignored.sh" "$WORK/ondisk/scripts/untracked.sh" \
    "$WORK/ondisk/scripts/onlyuntracked/x.sh" || harness "fixture ondisk"
run_guard ondisk; rc=$?
if [ "$rc" = 1 ] && grep -q 'README.md:1: cites missing scripts/ignored.sh' "$WORK/ondisk.err" \
  && grep -q 'README.md:2: cites missing scripts/untracked.sh' "$WORK/ondisk.err" \
  && grep -q 'README.md:3: cites missing scripts/onlyuntracked' "$WORK/ondisk.err" \
  && [ "$(grep -c '^VIOLATION' "$WORK/ondisk.err")" = 3 ]; then
  pass "gitignored and untracked targets fail"
else fail "gitignored and untracked targets fail (rc=$rc: $(cat "$WORK/ondisk.err"))"; fi

# 2c. A fresh clone gets the same verdict as the work tree it came from.
for name in dangling clean ondisk; do
  run_guard "$name"; want_rc=$?
  want="$(grep '^VIOLATION' "$WORK/$name.err")"
  git clone -q "$WORK/$name" "$WORK/$name-clone" || harness "git clone $name"
  run_guard "$name-clone"; rc=$?
  got="$(grep '^VIOLATION' "$WORK/$name-clone.err")"
  if [ "$rc" = "$want_rc" ] && [ "$got" = "$want" ]; then
    pass "fresh clone of $name agrees"
  else fail "fresh clone of $name agrees (rc=$rc want=$want_rc: $got vs $want)"; fi
done

# 2d. A `..` that climbs out of the root resolves nowhere.
new_repo escape ''
mkdir -p "$WORK/escape/scripts" && touch "$WORK/escape/scripts/real.sh" || harness "fixture escape"
echo 'Outside: `../scripts/real.sh`.' >"$WORK/escape/README.md" || harness "write"
commit_repo escape
run_guard escape; rc=$?
if [ "$rc" = 1 ] && grep -q 'README.md:1: cites missing ../scripts/real.sh' "$WORK/escape.err"; then
  pass "root-escaping .. fails"
else fail "root-escaping .. fails (rc=$rc: $(cat "$WORK/escape.err"))"; fi

# 3. A dangling path inside CHANGELOG.md is ignored.
new_repo changelog ''
mkdir -p "$WORK/changelog/pkg" || harness "fixture changelog"
echo '- removed `scripts/gone.sh`' >"$WORK/changelog/CHANGELOG.md" || harness "write"
echo '- removed `scripts/gone.sh`' >"$WORK/changelog/pkg/CHANGELOG.md" || harness "write"
commit_repo changelog
run_guard changelog; rc=$?
[ "$rc" = 0 ] && pass "CHANGELOG.md is skipped" \
  || fail "CHANGELOG.md is skipped (rc=$rc: $(cat "$WORK/changelog.err"))"

# 4. A package-relative path resolves from the citing file's directory.
new_repo relative ''
mkdir -p "$WORK/relative/pkg/scripts" && touch "$WORK/relative/pkg/scripts/x.sh" \
  || harness "fixture relative"
echo 'Run `scripts/x.sh`, `$SKILL_DIR/scripts/x.sh` or `${SKILL_DIR}/scripts/x.sh`.' \
  >"$WORK/relative/pkg/README.md" || harness "write"
commit_repo relative
run_guard relative; rc=$?
[ "$rc" = 0 ] && pass "package-relative path resolves" \
  || fail "package-relative path resolves (rc=$rc: $(cat "$WORK/relative.err"))"

# 5. A stale allowlist entry fails.
new_repo stale 'scripts/unused.sh  # nothing cites this'
echo 'No citations here.' >"$WORK/stale/README.md" || harness "write"
commit_repo stale
run_guard stale; rc=$?
if [ "$rc" = 1 ] && grep -q 'stale entry scripts/unused.sh' "$WORK/stale.err"; then
  pass "stale allowlist entry fails"
else fail "stale allowlist entry fails (rc=$rc: $(cat "$WORK/stale.err"))"; fi

# 6. A missing allowlist cannot run.
run_guard clean "$WORK/no-such-allowlist.txt"; rc=$?
if [ "$rc" = 2 ] && grep -q 'HARNESS ERROR:.*allowlist.*unreadable' "$WORK/clean.err"; then
  pass "missing allowlist exits 2"
else fail "missing allowlist exits 2 (rc=$rc)"; fi

# 7. A root that is not a git work tree cannot run.
mkdir -p "$WORK/plain" && touch "$WORK/plain/allow.txt" || harness "fixture plain"
run_guard plain; rc=$?
if [ "$rc" = 2 ] && grep -q 'HARNESS ERROR:.*not a git work tree' "$WORK/plain.err"; then
  pass "non-git root exits 2"
else fail "non-git root exits 2 (rc=$rc)"; fi

# 7b. A path-like *.sh citation outside scripts/ and docker/ is checked (#3944).
new_repo shdangling ''
printf '%s\n' 'Intro.' 'Run `hooks/lib/missing.sh`.' 'Bare `common.sh` is not a citation.' \
  >"$WORK/shdangling/README.md" || harness "write"
commit_repo shdangling
run_guard shdangling; rc=$?
if [ "$rc" = 1 ] && grep -q 'README.md:2: cites missing hooks/lib/missing.sh' "$WORK/shdangling.err" \
  && [ "$(grep -c '^VIOLATION' "$WORK/shdangling.err")" = 1 ]; then
  pass "dangling *.sh path fails"
else fail "dangling *.sh path fails (rc=$rc: $(cat "$WORK/shdangling.err"))"; fi

# 7c. *.sh citations resolve by suffix and by walk; machine paths, URLs and
#     non-.sh extensions are not citations.
new_repo shclean ''
mkdir -p "$WORK/shclean/plugin/hooks/lib" "$WORK/shclean/docs" "$WORK/shclean/tool" \
  && touch "$WORK/shclean/plugin/hooks/lib/guard.sh" "$WORK/shclean/docs/x.sh" \
    "$WORK/shclean/tool/y.sh" || harness "fixture shclean"
cat >"$WORK/shclean/docs/X.md" <<'MD'
Suffix: `hooks/lib/guard.sh`. Walk: `../tool/y.sh`. Bare: `./x.sh`.
Machine: `/tmp/a/b.sh` and `~/bin/c.sh`. Not shell: `hooks/lib/guard.shx`.
URL: https://x.ai/cli/install.sh is ignored.
MD
[ -s "$WORK/shclean/docs/X.md" ] || harness "write"
commit_repo shclean
run_guard shclean; rc=$?
[ "$rc" = 0 ] && pass "*.sh suffix and walk resolution" \
  || fail "*.sh suffix and walk resolution (rc=$rc: $(cat "$WORK/shclean.err"))"

# 7c2. Unresolved relative and partial-segment *.sh citations fail.
new_repo shneg ''
mkdir -p "$WORK/shneg/plugin/hooks/lib" "$WORK/shneg/docs" \
  && touch "$WORK/shneg/plugin/hooks/lib/guard.sh" || harness "fixture shneg"
printf '%s\n' 'Gone: `../tool/gone.sh`.' 'Partial: `ib/guard.sh`.' \
  'Quoted var: `"${CLAUDE_PLUGIN_ROOT}"/hooks/lib/missing.sh`.' \
  'Quoted var ok: `"$ROOT"/hooks/lib/guard.sh`.' \
  'Defaulted var ok: `"${ROOT:-.}/hooks/lib/guard.sh"`.' >"$WORK/shneg/docs/X.md" \
  || harness "write"
commit_repo shneg
run_guard shneg; rc=$?
if [ "$rc" = 1 ] && grep -q 'X.md:1: cites missing ../tool/gone.sh' "$WORK/shneg.err" \
  && grep -q 'X.md:2: cites missing ib/guard.sh' "$WORK/shneg.err" \
  && grep -q 'X.md:3: cites missing hooks/lib/missing.sh' "$WORK/shneg.err" \
  && [ "$(grep -c '^VIOLATION' "$WORK/shneg.err")" = 3 ]; then
  pass "unresolved *.sh citations fail"
else fail "unresolved *.sh citations fail (rc=$rc: $(cat "$WORK/shneg.err"))"; fi

# 7d. testdata Markdown is a fixture and skipped, except its README.md.
new_repo testdata ''
mkdir -p "$WORK/testdata/pkg/testdata" || harness "fixture testdata"
echo 'Run `hooks/lib/gone.sh`.' >"$WORK/testdata/pkg/testdata/golden.md" || harness "write"
echo 'Run `hooks/lib/gone.sh`.' >"$WORK/testdata/pkg/testdata/README.md" || harness "write"
commit_repo testdata
run_guard testdata; rc=$?
if [ "$rc" = 1 ] && grep -q 'testdata/README.md:1: cites missing hooks/lib/gone.sh' "$WORK/testdata.err" \
  && [ "$(grep -c '^VIOLATION' "$WORK/testdata.err")" = 1 ]; then
  pass "testdata fixtures skipped, README checked"
else fail "testdata fixtures skipped, README checked (rc=$rc: $(cat "$WORK/testdata.err"))"; fi

# 8. The real tree is clean.
bash "$GUARD" >/dev/null 2>"$WORK/real.err"; rc=$?
if [ "$rc" = 0 ]; then
  pass "real tree cites only existing scripts"
elif [ "$rc" = 2 ]; then
  harness "guard could not run on the real tree: $(cat "$WORK/real.err")"
else fail "real tree cites only existing scripts: $(cat "$WORK/real.err")"; fi

if [ "$fails" -gt 0 ]; then
  echo "test-check-doc-script-refs: $fails case(s) failed"
  exit 1
fi
echo "test-check-doc-script-refs: all cases passed"
