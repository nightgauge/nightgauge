#!/usr/bin/env bash
# Self-test for scripts/verify-archive-binaries.sh (#3064, #3798).
#
# Builds fixture tarballs laid out like GoReleaser's dist/, run from a temp git
# repository so GIT_REF resolves, and asserts the three outcomes: identical
# binaries and no skills/ -> 0, a differing binary or an archive that ships
# skills/ -> 1, and a missing or ambiguous input or unresolvable ref -> 2
# (HARNESS ERROR, nothing asserted).

set -uo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SUT="$SCRIPT_DIR/verify-archive-binaries.sh"
PASS=0
FAIL=0
ok()  { echo "  ok   $1"; PASS=$(( PASS + 1 )); }
bad() { echo "  FAIL $1" >&2; FAIL=$(( FAIL + 1 )); }

WORK="$(mktemp -d)" || { echo "HARNESS ERROR: mktemp failed" >&2; exit 2; }
trap 'rm -rf "$WORK"' EXIT

# The fixture repositories must not pick up the operator's hooks or signing.
export GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null
g() { git -C "$1" -c user.name=t -c user.email=t@example.invalid -c commit.gpgsign=false "${@:2}"; }

TARGETS=(darwin_arm64 darwin_amd64 linux_amd64)
NOTIFIER_DIR=nightgauge-notifier.app/Contents/MacOS

# pack ROOT TARGET [ENTRY...]: tar ROOT/stage/TARGET as that target's archive,
# carrying nightgauge, LICENSE, the staged notifier app (darwin) and any extra ENTRY.
pack() {
  local root="$1" t="$2" os="${2%_*}" arch="${2#*_}"
  shift 2
  [[ -d "$root/stage/$t/nightgauge-notifier.app" ]] && set -- nightgauge-notifier.app "$@"
  tar -czf "$root/dist/nightgauge_1.2.3_${os}_${arch}.tar.gz" -C "$root/stage/$t" nightgauge LICENSE "$@" \
    || { echo "HARNESS ERROR: could not build fixture tarball" >&2; exit 2; }
}

# fixture NAME: a fresh repo/ with one commit, plus dist/ and bin/ whose
# archives carry the bin/ bytes and no skills/.
fixture() {
  local root="$WORK/$1" t os arch
  mkdir -p "$root/dist" "$root/bin/$NOTIFIER_DIR" "$root/stage" "$root/repo"
  printf 'notifier\n' > "$root/bin/$NOTIFIER_DIR/nightgauge-notifier"
  printf 'readme\n' > "$root/repo/README"
  { g "$root/repo" init -q && g "$root/repo" add -A && g "$root/repo" commit -qm fixture; } \
    || { echo "HARNESS ERROR: could not build fixture repository" >&2; exit 2; }
  for t in "${TARGETS[@]}"; do
    os="${t%_*}"; arch="${t#*_}"
    printf 'binary %s\n' "$t" > "$root/bin/nightgauge-$os-$arch"
    mkdir -p "$root/stage/$t"
    cp "$root/bin/nightgauge-$os-$arch" "$root/stage/$t/nightgauge"
    printf 'license\n' > "$root/stage/$t/LICENSE"
    if [[ "$os" == darwin ]]; then
      mkdir -p "$root/stage/$t/$NOTIFIER_DIR"
      cp "$root/bin/$NOTIFIER_DIR/nightgauge-notifier" "$root/stage/$t/$NOTIFIER_DIR/"
    fi
    pack "$root" "$t"
  done
  echo "$root"
}

# run ROOT [REF]: the SUT from inside ROOT/repo, as the workflows run it.
run() { ( cd "$1/repo" && bash "$SUT" ../dist ../bin "${2:-HEAD}" ) > "$WORK/out" 2>&1; echo $?; }

echo "verify-archive-binaries self-test"

# 1. Archives carry the bin/ bytes and no skills/ -> 0.
root=$(fixture same)
rc=$(run "$root")
if [[ "$rc" == 0 ]] && grep -q 'All archive binaries match bin/, darwin archives carry the signed notifier, and no archive ships skills/' "$WORK/out"; then
  ok "identical binaries, no skills/ -> exit 0"
else
  bad "identical binaries, no skills/ -> exit 0 (got $rc)"; cat "$WORK/out" >&2
fi

# 2. One darwin bin/ binary was re-signed after packaging -> 1, naming it.
root=$(fixture differ)
printf 'signed\n' >> "$root/bin/nightgauge-darwin-amd64"
rc=$(run "$root")
if [[ "$rc" == 1 ]] && grep -q 'darwin_amd64.tar.gz carries a binary other than' "$WORK/out" \
   && grep -q 'ok   nightgauge_1.2.3_darwin_arm64.tar.gz == nightgauge-darwin-arm64' "$WORK/out" \
   && grep -q 'do not carry the signed bin/ binaries' "$WORK/out" \
   && ! grep -q 'ships skills/' "$WORK/out"; then
  ok "one archive differs -> exit 1, naming that archive"
else
  bad "one archive differs -> exit 1 (got $rc)"; cat "$WORK/out" >&2
fi

# 3. One archive ships skills/ -> 1, naming only that archive (#3798).
root=$(fixture skills)
mkdir -p "$root/stage/linux_amd64/skills/x"
printf 'skill\n' > "$root/stage/linux_amd64/skills/x/SKILL.md"
pack "$root" linux_amd64 skills
rc=$(run "$root")
if [[ "$rc" == 1 ]] \
   && grep -q '::error::nightgauge_1.2.3_linux_amd64.tar.gz ships skills/; release archives must not carry it' "$WORK/out" \
   && [[ "$(grep -c 'ships skills/' "$WORK/out")" == 1 ]] \
   && grep -q 'ok   nightgauge_1.2.3_darwin_arm64.tar.gz == nightgauge-darwin-arm64' "$WORK/out" \
   && grep -q 'ok   nightgauge_1.2.3_linux_amd64.tar.gz == nightgauge-linux-amd64' "$WORK/out" \
   && ! grep -q 'do not carry the signed bin/ binaries' "$WORK/out"; then
  ok "archive ships skills/ -> exit 1, naming that archive"
else
  bad "archive ships skills/ -> exit 1 (got $rc)"; cat "$WORK/out" >&2
fi

# 3b. A ./-prefixed skills/ entry is caught too.
root=$(fixture dotskills)
mkdir -p "$root/stage/darwin_arm64/skills"
printf 'skill\n' > "$root/stage/darwin_arm64/skills/SKILL.md"
tar -czf "$root/dist/nightgauge_1.2.3_darwin_arm64.tar.gz" -C "$root/stage/darwin_arm64" \
  nightgauge LICENSE ./skills
rc=$(run "$root")
if [[ "$rc" == 1 ]] && grep -q 'darwin_arm64.tar.gz ships skills/' "$WORK/out"; then
  ok "archive ships ./skills/ -> exit 1"
else
  bad "archive ships ./skills/ -> exit 1 (got $rc)"; cat "$WORK/out" >&2
fi

# 3c. A bare `skills` file entry is caught; near-miss names are not.
root=$(fixture bareskills)
printf 'x\n' > "$root/stage/darwin_amd64/skills"
pack "$root" darwin_amd64 skills
for t in darwin_arm64 linux_amd64; do
  mkdir -p "$root/stage/$t/skills-notes" "$root/stage/$t/opencode/skills"
  printf 'x\n' > "$root/stage/$t/skills.md"
  printf 'x\n' > "$root/stage/$t/skills-notes/a"
  printf 'x\n' > "$root/stage/$t/opencode/skills/a"
  pack "$root" "$t" skills.md skills-notes opencode
done
rc=$(run "$root")
if [[ "$rc" == 1 ]] && grep -q 'darwin_amd64.tar.gz ships skills/' "$WORK/out" \
   && [[ "$(grep -c 'ships skills/' "$WORK/out")" == 1 ]]; then
  ok "bare skills entry -> exit 1; skills.md, skills-notes/, opencode/skills/ pass"
else
  bad "bare skills entry / near misses (got $rc)"; cat "$WORK/out" >&2
fi

# 3d. Without sha256sum on PATH the shasum fallback still verifies -> 0.
if command -v shasum >/dev/null 2>&1; then
  nosum="$WORK/nosum-bin"
  mkdir -p "$nosum"
  IFS=: read -r -a pathdirs <<<"$PATH"
  for d in "${pathdirs[@]}"; do
    for f in "$d"/*; do
      n="${f##*/}"
      [[ -x "$f" && ! -d "$f" && "$n" != sha256sum && ! -e "$nosum/$n" ]] && ln -s "$f" "$nosum/$n"
    done
  done
  root=$(fixture nosum)
  rc=$(PATH="$nosum" run "$root")
  if [[ "$rc" == 0 ]] && grep -q 'All archive binaries match' "$WORK/out"; then
    ok "no sha256sum on PATH -> exit 0 (shasum fallback)"
  else
    bad "no sha256sum on PATH -> exit 0 (got $rc)"; cat "$WORK/out" >&2
  fi
else
  echo "  skip shasum-fallback case (no shasum on this host)"
fi

# 4. A missing archive -> 2.
root=$(fixture noarchive)
rm "$root/dist/nightgauge_1.2.3_linux_amd64.tar.gz"
rc=$(run "$root")
if [[ "$rc" == 2 ]] && grep -q 'HARNESS ERROR: expected one nightgauge_\*_linux_amd64' "$WORK/out"; then
  ok "missing archive -> exit 2 (HARNESS ERROR)"
else
  bad "missing archive -> exit 2 (got $rc)"; cat "$WORK/out" >&2
fi

# 5. Two archives for one target are ambiguous -> 2.
root=$(fixture twoarchives)
cp "$root/dist/nightgauge_1.2.3_darwin_arm64.tar.gz" "$root/dist/nightgauge_9.9.9_darwin_arm64.tar.gz"
rc=$(run "$root")
if [[ "$rc" == 2 ]] && grep -q 'found 2' "$WORK/out"; then
  ok "ambiguous archives -> exit 2 (HARNESS ERROR)"
else
  bad "ambiguous archives -> exit 2 (got $rc)"; cat "$WORK/out" >&2
fi

# 6. A missing bin/ binary -> 2.
root=$(fixture nobin)
rm "$root/bin/nightgauge-darwin-arm64"
rc=$(run "$root")
if [[ "$rc" == 2 ]] && grep -q 'HARNESS ERROR: missing .*nightgauge-darwin-arm64' "$WORK/out"; then
  ok "missing bin/ binary -> exit 2 (HARNESS ERROR)"
else
  bad "missing bin/ binary -> exit 2 (got $rc)"; cat "$WORK/out" >&2
fi

# 6b. Notifier app (#3249): absent from a darwin archive, re-signed after
# packaging, or present in the linux archive -> 1, each named.
root=$(fixture notifier)
rm -r "$root/stage/darwin_arm64/nightgauge-notifier.app"
pack "$root" darwin_arm64
printf 'resigned\n' >> "$root/bin/$NOTIFIER_DIR/nightgauge-notifier"
mkdir -p "$root/stage/linux_amd64/$NOTIFIER_DIR"
cp "$root/stage/darwin_amd64/$NOTIFIER_DIR/nightgauge-notifier" "$root/stage/linux_amd64/$NOTIFIER_DIR/"
pack "$root" linux_amd64
rc=$(run "$root")
if [[ "$rc" == 1 ]] && grep -q 'darwin_arm64.tar.gz lacks nightgauge-notifier.app' "$WORK/out" \
   && grep -q 'darwin_amd64.tar.gz carries a notifier other than' "$WORK/out" \
   && grep -q 'linux_amd64.tar.gz ships nightgauge-notifier.app' "$WORK/out"; then
  ok "missing, stale or misplaced notifier app -> exit 1, each named"
else
  bad "notifier app checks (got $rc)"; cat "$WORK/out" >&2
fi

# 6c. A missing bin/ notifier app -> 2.
root=$(fixture nonotifier)
rm -r "$root/bin/nightgauge-notifier.app"
rc=$(run "$root")
if [[ "$rc" == 2 ]] && grep -q 'HARNESS ERROR: missing .*nightgauge-notifier' "$WORK/out"; then
  ok "missing bin/ notifier app -> exit 2 (HARNESS ERROR)"
else
  bad "missing bin/ notifier app -> exit 2 (got $rc)"; cat "$WORK/out" >&2
fi

# 7. An archive without a nightgauge binary -> 2.
root=$(fixture empty)
tar -czf "$root/dist/nightgauge_1.2.3_darwin_arm64.tar.gz" -C "$root/stage/darwin_arm64" LICENSE
rc=$(run "$root")
if [[ "$rc" == 2 ]] && grep -q "no 'nightgauge' binary inside" "$WORK/out"; then
  ok "archive without the binary -> exit 2 (HARNESS ERROR)"
else
  bad "archive without the binary -> exit 2 (got $rc)"; cat "$WORK/out" >&2
fi

# 8. A ref that does not resolve -> 2.
root=$(fixture badref)
rc=$(run "$root" no-such-ref)
if [[ "$rc" == 2 ]] && grep -q 'HARNESS ERROR: git ref does not resolve' "$WORK/out"; then
  ok "unknown ref -> exit 2 (HARNESS ERROR)"
else
  bad "unknown ref -> exit 2 (got $rc)"; cat "$WORK/out" >&2
fi

# 9. Wrong argument count -> 2.
rc=$( bash "$SUT" "$WORK" > "$WORK/out" 2>&1; echo $?)
if [[ "$rc" == 2 ]] && grep -q 'usage' "$WORK/out"; then
  ok "wrong arguments -> exit 2"
else
  bad "wrong arguments -> exit 2 (got $rc)"; cat "$WORK/out" >&2
fi

echo
echo "verify-archive-binaries: $PASS passed, $FAIL failed"
[[ "$FAIL" -eq 0 ]] || exit 1
