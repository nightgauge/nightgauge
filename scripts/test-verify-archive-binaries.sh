#!/usr/bin/env bash
# Self-test for scripts/verify-archive-binaries.sh (#3064, #3774).
#
# Builds fixture tarballs laid out like GoReleaser's dist/ and asserts the
# three outcomes: identical -> 0, a differing binary or skills/ tree -> 1, and
# a missing or ambiguous input -> 2 (HARNESS ERROR, nothing asserted).

set -uo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SUT="$SCRIPT_DIR/verify-archive-binaries.sh"
PASS=0
FAIL=0
ok()  { echo "  ok   $1"; PASS=$(( PASS + 1 )); }
bad() { echo "  FAIL $1" >&2; FAIL=$(( FAIL + 1 )); }

WORK="$(mktemp -d)" || { echo "HARNESS ERROR: mktemp failed" >&2; exit 2; }
trap 'rm -rf "$WORK"' EXIT

TARGETS=(darwin_arm64 darwin_amd64 linux_amd64)

# fixture NAME: a fresh dist/, bin/ and skills/ whose archives match exactly.
fixture() {
  local root="$WORK/$1" t os arch
  mkdir -p "$root/dist" "$root/bin" "$root/stage" "$root/skills/nightgauge-feature-dev/_includes"
  printf 'skill\n' > "$root/skills/nightgauge-feature-dev/SKILL.md"
  printf 'include\n' > "$root/skills/nightgauge-feature-dev/_includes/a.md"
  for t in "${TARGETS[@]}"; do
    os="${t%_*}"; arch="${t#*_}"
    printf 'binary %s\n' "$t" > "$root/bin/nightgauge-$os-$arch"
    mkdir -p "$root/stage/$t"
    cp "$root/bin/nightgauge-$os-$arch" "$root/stage/$t/nightgauge"
    printf 'license\n' > "$root/stage/$t/LICENSE"
    cp -R "$root/skills" "$root/stage/$t/skills"
    tar -czf "$root/dist/nightgauge_1.2.3_${os}_${arch}.tar.gz" \
      -C "$root/stage/$t" nightgauge LICENSE skills \
      || { echo "HARNESS ERROR: could not build fixture tarball" >&2; exit 2; }
  done
  echo "$root"
}

run() { bash "$SUT" "$1/dist" "$1/bin" "$1/skills" > "$WORK/out" 2>&1; echo $?; }

echo "verify-archive-binaries self-test"

# 1. Archives carry the bin/ bytes -> 0.
root=$(fixture same)
rc=$(run "$root")
if [[ "$rc" == 0 ]] && grep -q 'All archive binaries match' "$WORK/out"; then
  ok "identical binaries -> exit 0"
else
  bad "identical binaries -> exit 0 (got $rc)"; cat "$WORK/out" >&2
fi

# 2. One darwin bin/ binary was re-signed after packaging -> 1, naming it.
root=$(fixture differ)
printf 'signed\n' >> "$root/bin/nightgauge-darwin-amd64"
rc=$(run "$root")
if [[ "$rc" == 1 ]] && grep -q 'darwin_amd64.tar.gz carries a binary other than' "$WORK/out" \
   && grep -q 'ok   nightgauge_1.2.3_darwin_arm64.tar.gz == nightgauge-darwin-arm64' "$WORK/out" \
   && grep -q 'do not carry the signed bin/ binaries' "$WORK/out" \
   && ! grep -q "do not ship the tag's skills/" "$WORK/out"; then
  ok "one archive differs -> exit 1, naming that archive"
else
  bad "one archive differs -> exit 1 (got $rc)"; cat "$WORK/out" >&2
fi

# 3. A missing archive -> 2.
root=$(fixture noarchive)
rm "$root/dist/nightgauge_1.2.3_linux_amd64.tar.gz"
rc=$(run "$root")
if [[ "$rc" == 2 ]] && grep -q 'HARNESS ERROR: expected one nightgauge_\*_linux_amd64' "$WORK/out"; then
  ok "missing archive -> exit 2 (HARNESS ERROR)"
else
  bad "missing archive -> exit 2 (got $rc)"; cat "$WORK/out" >&2
fi

# 4. Two archives for one target are ambiguous -> 2.
root=$(fixture twoarchives)
cp "$root/dist/nightgauge_1.2.3_darwin_arm64.tar.gz" "$root/dist/nightgauge_9.9.9_darwin_arm64.tar.gz"
rc=$(run "$root")
if [[ "$rc" == 2 ]] && grep -q 'found 2' "$WORK/out"; then
  ok "ambiguous archives -> exit 2 (HARNESS ERROR)"
else
  bad "ambiguous archives -> exit 2 (got $rc)"; cat "$WORK/out" >&2
fi

# 5. A missing bin/ binary -> 2.
root=$(fixture nobin)
rm "$root/bin/nightgauge-darwin-arm64"
rc=$(run "$root")
if [[ "$rc" == 2 ]] && grep -q 'HARNESS ERROR: missing .*nightgauge-darwin-arm64' "$WORK/out"; then
  ok "missing bin/ binary -> exit 2 (HARNESS ERROR)"
else
  bad "missing bin/ binary -> exit 2 (got $rc)"; cat "$WORK/out" >&2
fi

# 6. An archive without a nightgauge binary -> 2.
root=$(fixture empty)
tar -czf "$root/dist/nightgauge_1.2.3_darwin_arm64.tar.gz" -C "$root/stage/darwin_arm64" LICENSE
rc=$(run "$root")
if [[ "$rc" == 2 ]] && grep -q "no 'nightgauge' binary inside" "$WORK/out"; then
  ok "archive without the binary -> exit 2 (HARNESS ERROR)"
else
  bad "archive without the binary -> exit 2 (got $rc)"; cat "$WORK/out" >&2
fi

# 7. An archive without skills/ -> 1, naming it (#3774).
root=$(fixture noskills)
tar -czf "$root/dist/nightgauge_1.2.3_linux_amd64.tar.gz" -C "$root/stage/linux_amd64" nightgauge LICENSE
rc=$(run "$root")
if [[ "$rc" == 1 ]] && grep -q 'linux_amd64.tar.gz does not ship skills/' "$WORK/out" \
   && grep -q 'ok   nightgauge_1.2.3_darwin_arm64.tar.gz skills/' "$WORK/out"; then
  ok "archive without skills/ -> exit 1, naming that archive"
else
  bad "archive without skills/ -> exit 1 (got $rc)"; cat "$WORK/out" >&2
fi

# 8. An archive whose skills/ drifted from the source -> 1, printing the drift.
root=$(fixture skillsdrift)
printf 'edited\n' >> "$root/stage/darwin_amd64/skills/nightgauge-feature-dev/_includes/a.md"
tar -czf "$root/dist/nightgauge_1.2.3_darwin_amd64.tar.gz" -C "$root/stage/darwin_amd64" nightgauge LICENSE skills
rc=$(run "$root")
if [[ "$rc" == 1 ]] && grep -q 'darwin_amd64.tar.gz ships a skills/ tree other than' "$WORK/out" \
   && grep -q '_includes/a.md' "$WORK/out"; then
  ok "drifted skills/ -> exit 1, printing the differing file"
else
  bad "drifted skills/ -> exit 1 (got $rc)"; cat "$WORK/out" >&2
fi

# 9. A source skill the archive lacks is drift too -> 1.
root=$(fixture skillsextra)
printf 'new\n' > "$root/skills/nightgauge-feature-dev/NEW.md"
rc=$(run "$root")
if [[ "$rc" == 1 ]] && grep -q 'NEW.md' "$WORK/out"; then
  ok "skills/ missing a source file -> exit 1"
else
  bad "skills/ missing a source file -> exit 1 (got $rc)"; cat "$WORK/out" >&2
fi

# 10. An archive shipping a skill the source lacks -> 1, naming it.
root=$(fixture skillsplanted)
printf 'planted\n' > "$root/stage/linux_amd64/skills/nightgauge-feature-dev/PLANTED.md"
tar -czf "$root/dist/nightgauge_1.2.3_linux_amd64.tar.gz" -C "$root/stage/linux_amd64" nightgauge LICENSE skills
rc=$(run "$root")
if [[ "$rc" == 1 ]] && grep -q 'PLANTED.md' "$WORK/out" \
   && grep -q "do not ship the tag's skills/" "$WORK/out" \
   && ! grep -q 'do not carry the signed bin/ binaries' "$WORK/out"; then
  ok "archive skills/ with an extra file -> exit 1, naming it"
else
  bad "archive skills/ with an extra file -> exit 1 (got $rc)"; cat "$WORK/out" >&2
fi

# 11. An empty SKILLS_SRC directory -> 2 (nothing to compare against).
root=$(fixture emptyskillsrc)
rm -rf "$root/skills"; mkdir -p "$root/skills/sub"
rc=$(run "$root")
if [[ "$rc" == 2 ]] && grep -q 'HARNESS ERROR: skills directory is empty' "$WORK/out"; then
  ok "empty skills source -> exit 2 (HARNESS ERROR)"
else
  bad "empty skills source -> exit 2 (got $rc)"; cat "$WORK/out" >&2
fi

# 12. A skills/ that cannot be compared (unreadable source file) -> 2.
if [[ "$(id -u)" != 0 ]]; then
  root=$(fixture unreadable)
  chmod 000 "$root/skills/nightgauge-feature-dev/SKILL.md"
  rc=$(run "$root")
  chmod 644 "$root/skills/nightgauge-feature-dev/SKILL.md"
  if [[ "$rc" == 2 ]] && grep -q 'HARNESS ERROR: could not compare' "$WORK/out"; then
    ok "uncomparable skills/ -> exit 2 (HARNESS ERROR)"
  else
    bad "uncomparable skills/ -> exit 2 (got $rc)"; cat "$WORK/out" >&2
  fi
fi

# 13. A missing SKILLS_SRC directory -> 2.
root=$(fixture noskillsrc)
rm -rf "$root/skills"
rc=$(run "$root")
if [[ "$rc" == 2 ]] && grep -q 'HARNESS ERROR: skills directory not found' "$WORK/out"; then
  ok "missing skills source -> exit 2 (HARNESS ERROR)"
else
  bad "missing skills source -> exit 2 (got $rc)"; cat "$WORK/out" >&2
fi

# 14. Wrong argument count -> 2.
rc=$( bash "$SUT" "$WORK" > "$WORK/out" 2>&1; echo $?)
if [[ "$rc" == 2 ]] && grep -q 'usage' "$WORK/out"; then
  ok "wrong arguments -> exit 2"
else
  bad "wrong arguments -> exit 2 (got $rc)"; cat "$WORK/out" >&2
fi

echo
echo "verify-archive-binaries: $PASS passed, $FAIL failed"
[[ "$FAIL" -eq 0 ]] || exit 1
