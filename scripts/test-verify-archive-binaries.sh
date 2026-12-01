#!/usr/bin/env bash
# Self-test for scripts/verify-archive-binaries.sh (#3064, #3774).
#
# Builds fixture tarballs laid out like GoReleaser's dist/, from a temp git
# repository whose committed skills/ is the expected tree, and asserts the three
# outcomes: identical -> 0, a differing binary or skills/ tree (content, an extra
# or untracked file, a missing file, an exec bit) -> 1, and a missing or
# ambiguous input or unresolvable ref -> 2 (HARNESS ERROR, nothing asserted).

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

# pack ROOT TARGET: re-tar ROOT/stage/TARGET as that target's archive.
pack() {
  local os="${2%_*}" arch="${2#*_}"
  tar -czf "$1/dist/nightgauge_1.2.3_${os}_${arch}.tar.gz" -C "$1/stage/$2" nightgauge LICENSE skills \
    || { echo "HARNESS ERROR: could not build fixture tarball" >&2; exit 2; }
}

# fixture NAME: a fresh repo/ with committed skills/, plus dist/ and bin/ whose
# archives carry exactly that commit's tree.
fixture() {
  local root="$WORK/$1" t os arch
  mkdir -p "$root/dist" "$root/bin" "$root/stage" "$root/repo/skills/nightgauge-feature-dev/_includes"
  printf 'skill\n' > "$root/repo/skills/nightgauge-feature-dev/SKILL.md"
  printf 'include\n' > "$root/repo/skills/nightgauge-feature-dev/_includes/a.md"
  printf '#!/bin/sh\n' > "$root/repo/skills/nightgauge-feature-dev/run.sh"
  chmod 755 "$root/repo/skills/nightgauge-feature-dev/run.sh"
  printf '*.local\n' > "$root/repo/.gitignore"
  { g "$root/repo" init -q && g "$root/repo" add -A && g "$root/repo" commit -qm fixture; } \
    || { echo "HARNESS ERROR: could not build fixture repository" >&2; exit 2; }
  for t in "${TARGETS[@]}"; do
    os="${t%_*}"; arch="${t#*_}"
    printf 'binary %s\n' "$t" > "$root/bin/nightgauge-$os-$arch"
    mkdir -p "$root/stage/$t"
    cp "$root/bin/nightgauge-$os-$arch" "$root/stage/$t/nightgauge"
    printf 'license\n' > "$root/stage/$t/LICENSE"
    g "$root/repo" archive --format=tar HEAD skills | tar -xpf - -C "$root/stage/$t" \
      || { echo "HARNESS ERROR: could not stage fixture skills/" >&2; exit 2; }
    pack "$root" "$t"
  done
  echo "$root"
}

# run ROOT [REF]: the SUT from inside ROOT/repo, as the workflows run it.
run() { ( cd "$1/repo" && bash "$SUT" ../dist ../bin "${2:-HEAD}" ) > "$WORK/out" 2>&1; echo $?; }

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
   && ! grep -q "do not ship the commit's skills/" "$WORK/out"; then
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
pack "$root" darwin_amd64
rc=$(run "$root")
if [[ "$rc" == 1 ]] && grep -q 'darwin_amd64.tar.gz ships a skills/ tree other than' "$WORK/out" \
   && grep -q '_includes/a.md' "$WORK/out"; then
  ok "drifted skills/ -> exit 1, printing the differing file"
else
  bad "drifted skills/ -> exit 1 (got $rc)"; cat "$WORK/out" >&2
fi

# 9. A committed skill the archive lacks is drift too -> 1.
root=$(fixture skillsextra)
printf 'new\n' > "$root/repo/skills/nightgauge-feature-dev/NEW.md"
g "$root/repo" add -A && g "$root/repo" commit -qm new
rc=$(run "$root")
if [[ "$rc" == 1 ]] && grep -q 'NEW.md' "$WORK/out"; then
  ok "skills/ missing a source file -> exit 1"
else
  bad "skills/ missing a source file -> exit 1 (got $rc)"; cat "$WORK/out" >&2
fi

# 10. An archive shipping a skill the source lacks -> 1, naming it.
root=$(fixture skillsplanted)
printf 'planted\n' > "$root/stage/linux_amd64/skills/nightgauge-feature-dev/PLANTED.md"
pack "$root" linux_amd64
rc=$(run "$root")
if [[ "$rc" == 1 ]] && grep -q 'PLANTED.md' "$WORK/out" \
   && grep -q "do not ship the commit's skills/" "$WORK/out" \
   && ! grep -q 'do not carry the signed bin/ binaries' "$WORK/out"; then
  ok "archive skills/ with an extra file -> exit 1, naming it"
else
  bad "archive skills/ with an extra file -> exit 1 (got $rc)"; cat "$WORK/out" >&2
fi

# 11. A gitignored file GoReleaser packed from the working tree -> 1 (#3774):
# the on-disk directory holds it, so only the git tree catches it.
root=$(fixture gitignored)
printf 'scratch\n' > "$root/repo/skills/nightgauge-feature-dev/notes.local"
cp "$root/repo/skills/nightgauge-feature-dev/notes.local" "$root/stage/darwin_arm64/skills/nightgauge-feature-dev/"
pack "$root" darwin_arm64
rc=$(run "$root")
if [[ "$rc" == 1 ]] && grep -q 'darwin_arm64.tar.gz ships a skills/ tree other than' "$WORK/out" \
   && grep -q '^> skills/nightgauge-feature-dev/notes.local' "$WORK/out"; then
  ok "gitignored file in archive skills/ -> exit 1, naming it"
else
  bad "gitignored file in archive skills/ -> exit 1 (got $rc)"; cat "$WORK/out" >&2
fi

# 12. An exec bit flipped on one archived file, content unchanged -> 1.
root=$(fixture execbit)
chmod 644 "$root/stage/linux_amd64/skills/nightgauge-feature-dev/run.sh"
pack "$root" linux_amd64
rc=$(run "$root")
if [[ "$rc" == 1 ]] && grep -q 'linux_amd64.tar.gz ships a skills/ tree other than' "$WORK/out" \
   && grep -qE '^< skills/nightgauge-feature-dev/run.sh\tf\tx' "$WORK/out" \
   && grep -qE '^> skills/nightgauge-feature-dev/run.sh\tf\t-' "$WORK/out"; then
  ok "exec bit flipped in archive skills/ -> exit 1"
else
  bad "exec bit flipped in archive skills/ -> exit 1 (got $rc)"; cat "$WORK/out" >&2
fi

# 12b. A committed symlink the archive ships as a regular file -> 1.
root=$(fixture symlink)
ln -s SKILL.md "$root/repo/skills/nightgauge-feature-dev/LINK.md"
g "$root/repo" add -A && g "$root/repo" commit -qm link
for t in "${TARGETS[@]}"; do
  rm -rf "$root/stage/$t/skills"
  g "$root/repo" archive --format=tar HEAD skills | tar -xpf - -C "$root/stage/$t"
  pack "$root" "$t"
done
rm "$root/stage/darwin_amd64/skills/nightgauge-feature-dev/LINK.md"
cp "$root/repo/skills/nightgauge-feature-dev/SKILL.md" "$root/stage/darwin_amd64/skills/nightgauge-feature-dev/LINK.md"
pack "$root" darwin_amd64
rc=$(run "$root")
if [[ "$rc" == 1 ]] && grep -q 'ok   nightgauge_1.2.3_darwin_arm64.tar.gz skills/' "$WORK/out" \
   && grep -qE '^< skills/nightgauge-feature-dev/LINK.md\tl' "$WORK/out" \
   && grep -qE '^> skills/nightgauge-feature-dev/LINK.md\tf' "$WORK/out"; then
  ok "symlink shipped as a regular file -> exit 1"
else
  bad "symlink shipped as a regular file -> exit 1 (got $rc)"; cat "$WORK/out" >&2
fi

# 12c. A committed symlink shipped intact passes clean: only regular files are
# batch-hashed, and the link target is still recorded.
root=$(fixture symlinkclean)
ln -s SKILL.md "$root/repo/skills/nightgauge-feature-dev/LINK.md"
g "$root/repo" add -A && g "$root/repo" commit -qm link
for t in "${TARGETS[@]}"; do
  rm -rf "$root/stage/$t/skills"
  g "$root/repo" archive --format=tar HEAD skills | tar -xpf - -C "$root/stage/$t"
  pack "$root" "$t"
done
rc=$(run "$root")
if [[ "$rc" == 0 ]] && grep -q 'All archive binaries match' "$WORK/out"; then
  ok "symlink shipped intact -> exit 0"
else
  bad "symlink shipped intact -> exit 0 (got $rc)"; cat "$WORK/out" >&2
fi

# 12d. Without sha256sum on PATH the shasum fallback hashes the batch and
# yields the same digests: clean -> 0, drift -> 1 with identical drift lines.
if ! command -v shasum >/dev/null 2>&1; then
  echo "  skip shasum-fallback and stub-hasher cases (no shasum on this host)"
else
nosum="$WORK/nosum-bin"
mkdir -p "$nosum"
IFS=: read -r -a pathdirs <<<"$PATH"
for d in "${pathdirs[@]}"; do
  for f in "$d"/*; do
    n="${f##*/}"
    [[ -x "$f" && ! -d "$f" && "$n" != sha256sum && ! -e "$nosum/$n" ]] && ln -s "$f" "$nosum/$n"
  done
done
root=$(fixture nosumclean)
rc=$(PATH="$nosum" run "$root")
if [[ "$rc" == 0 ]] && grep -q 'All archive binaries match' "$WORK/out"; then
  ok "no sha256sum on PATH, clean -> exit 0 (shasum fallback)"
else
  bad "no sha256sum on PATH, clean -> exit 0 (got $rc)"; cat "$WORK/out" >&2
fi
# The archived SKILL.md's exact digest pins digest-to-file mapping by order.
want_skill="$(printf 'skill\nedited\n' | "$nosum/shasum" -a 256 | cut -d' ' -f1)"
root=$(fixture nosumdrift)
printf 'edited\n' >> "$root/stage/darwin_amd64/skills/nightgauge-feature-dev/SKILL.md"
pack "$root" darwin_amd64
rc=$(run "$root"); grep -E '^[<>] ' "$WORK/out" > "$WORK/drift.default"
rc2=$(PATH="$nosum" run "$root"); grep -E '^[<>] ' "$WORK/out" > "$WORK/drift.nosum"
if [[ "$rc" == 1 && "$rc2" == 1 ]] && grep -q 'SKILL.md' "$WORK/drift.nosum" \
   && cmp -s "$WORK/drift.default" "$WORK/drift.nosum" \
   && grep -qF "$(printf '> skills/nightgauge-feature-dev/SKILL.md\tf\t-\t%s' "$want_skill")" "$WORK/drift.nosum"; then
  ok "no sha256sum on PATH, drift -> exit 1, same digests as default hasher"
else
  bad "no sha256sum on PATH, drift -> exit 1 (got $rc/$rc2)"; cat "$WORK/out" >&2
fi

# 12e. The batched hash of skills/ fails or drops or blanks a line -> 2. A stub
# sha256sum ahead of the real one breaks only the batch call (its arguments
# start with skills/), and forwards the binary digests to shasum.
stub_hasher() { # stub_hasher DIR MODE: MODE is fail, short or blank
  local mode="$2"
  mkdir -p "$1"
  cat > "$1/sha256sum" <<STUB
#!/bin/bash
[[ "\${2:-}" == skills/* ]] || exec "$nosum/shasum" -a 256 "\$@"
case "$mode" in
  fail) echo "stub: cannot read" >&2; exit 1 ;;
  short) "$nosum/shasum" -a 256 "\$@" | sed 1d ;;
  blank) "$nosum/shasum" -a 256 "\$@" | sed "1s/^[^ ]*//" ;;
esac
STUB
  chmod 755 "$1/sha256sum"
}
for mode in fail short blank; do
  stub_hasher "$WORK/stub-$mode" "$mode"
  root=$(fixture "stub$mode")
  rc=$(PATH="$WORK/stub-$mode:$nosum" run "$root")
  if [[ "$rc" == 2 ]] && grep -q 'HARNESS ERROR: could not hash skills/ from HEAD' "$WORK/out"; then
    ok "batched skills/ hash ($mode) -> exit 2 (could not hash skills/)"
  else
    bad "batched skills/ hash ($mode) -> exit 2 (got $rc)"; cat "$WORK/out" >&2
  fi
done
fi

# 13. A ref that does not resolve -> 2.
root=$(fixture badref)
rc=$(run "$root" no-such-ref)
if [[ "$rc" == 2 ]] && grep -q 'HARNESS ERROR: git ref does not resolve' "$WORK/out"; then
  ok "unknown ref -> exit 2 (HARNESS ERROR)"
else
  bad "unknown ref -> exit 2 (got $rc)"; cat "$WORK/out" >&2
fi

# 13b. A ref with no skills/ in its tree -> 2 (nothing to compare against).
root=$(fixture noskillsatref)
g "$root/repo" rm -rqf skills && g "$root/repo" commit -qm drop
rc=$(run "$root")
if [[ "$rc" == 2 ]] && grep -q 'HARNESS ERROR: could not read skills/ from HEAD' "$WORK/out"; then
  ok "ref without skills/ -> exit 2 (HARNESS ERROR)"
else
  bad "ref without skills/ -> exit 2 (got $rc)"; cat "$WORK/out" >&2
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
