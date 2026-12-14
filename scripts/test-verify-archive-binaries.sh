#!/usr/bin/env bash
# Self-test for scripts/verify-archive-binaries.sh (#3064, #3798).
#
# Builds fixture tarballs laid out like GoReleaser's dist/, run from a temp git
# repository so GIT_REF resolves, and asserts the three outcomes: identical
# binaries and no skills/ -> 0, a differing binary or an archive that ships
# skills/ -> 1, a missing, incomplete or (on macOS) unverifiable notifier
# bundle -> 1 (#3249, #4103), a bundle without its CFBundleIconFile resource
# -> 1 on every OS (#4110), and a missing or ambiguous input or unresolvable ref -> 2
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

# On macOS the fixtures are real ad-hoc signed Mach-Os so the codesign arm runs.
DARWIN=0
[[ "$(uname -s)" == Darwin ]] && DARWIN=1

# make_app DIR [ICON]: a notifier bundle with Info.plist, a Resources icon
# named ICON (default nightgauge.icns, #4104, #4110) and a signature seal; on
# macOS an ad-hoc signed copy of /usr/bin/true, signed after Resources is
# written, elsewhere placeholder files. The plist puts each <key> and <string>
# on its own tab-indented line, as cmd/nightgauge-notifier/Info.plist does.
GENERIC_ICNS=/System/Library/CoreServices/CoreTypes.bundle/Contents/Resources/GenericApplicationIcon.icns
make_app() {
  local icon="${2:-nightgauge.icns}"
  mkdir -p "$1/Contents/MacOS" "$1/Contents/Resources"
  printf '<?xml version="1.0" encoding="UTF-8"?>\n<plist version="1.0">\n<dict>\n\t<key>CFBundleIdentifier</key>\n\t<string>com.nightgauge.notifier</string>\n\t<key>CFBundleExecutable</key>\n\t<string>nightgauge-notifier</string>\n\t<key>CFBundleIconFile</key>\n\t<string>%s</string>\n</dict>\n</plist>\n' \
    "$icon" > "$1/Contents/Info.plist"
  if [[ -f "$GENERIC_ICNS" ]]; then
    cp "$GENERIC_ICNS" "$1/Contents/Resources/$icon"
  else
    printf 'icns\n' > "$1/Contents/Resources/$icon"
  fi
  if [[ "$DARWIN" == 1 ]]; then
    cp /usr/bin/true "$1/Contents/MacOS/nightgauge-notifier"
    codesign --force --sign - "$1" 2>/dev/null \
      || { echo "HARNESS ERROR: could not sign fixture app" >&2; exit 2; }
  else
    printf 'notifier\n' > "$1/Contents/MacOS/nightgauge-notifier"
    mkdir -p "$1/Contents/_CodeSignature"
    printf 'seal\n' > "$1/Contents/_CodeSignature/CodeResources"
  fi
}

# pack ROOT TARGET [ENTRY...]: tar ROOT/stage/TARGET as that target's archive,
# carrying nightgauge, LICENSE, the staged notifier app (darwin) and any extra ENTRY.
pack() {
  local root="$1" t="$2" os="${2%_*}" arch="${2#*_}"
  shift 2
  [[ -d "$root/stage/$t/nightgauge-notifier.app" ]] && set -- nightgauge-notifier.app "$@"
  tar -czf "$root/dist/nightgauge_1.2.3_${os}_${arch}.tar.gz" -C "$root/stage/$t" nightgauge LICENSE "$@" \
    || { echo "HARNESS ERROR: could not build fixture tarball" >&2; exit 2; }
}

# fixture NAME [ICON]: a fresh repo/ with one commit, plus dist/ and bin/ whose
# archives carry the bin/ bytes and no skills/.
fixture() {
  local root="$WORK/$1" t os arch
  mkdir -p "$root/dist" "$root/bin/$NOTIFIER_DIR" "$root/stage" "$root/repo"
  make_app "$root/bin/nightgauge-notifier.app" "${2:-}"
  printf 'readme\n' > "$root/repo/README"
  { g "$root/repo" init -q && g "$root/repo" add -A && g "$root/repo" commit -qm fixture; } \
    || { echo "HARNESS ERROR: could not build fixture repository" >&2; exit 2; }
  for t in "${TARGETS[@]}"; do
    os="${t%_*}"; arch="${t#*_}"
    if [[ "$os" == darwin && "$DARWIN" == 1 ]]; then
      cp /usr/bin/true "$root/bin/nightgauge-$os-$arch"
      codesign --force --sign - "$root/bin/nightgauge-$os-$arch" 2>/dev/null \
        || { echo "HARNESS ERROR: could not sign fixture binary" >&2; exit 2; }
    else
      printf 'binary %s\n' "$t" > "$root/bin/nightgauge-$os-$arch"
    fi
    mkdir -p "$root/stage/$t"
    cp "$root/bin/nightgauge-$os-$arch" "$root/stage/$t/nightgauge"
    printf 'license\n' > "$root/stage/$t/LICENSE"
    if [[ "$os" == darwin ]]; then
      cp -R "$root/bin/nightgauge-notifier.app" "$root/stage/$t/"
    fi
    pack "$root" "$t"
  done
  echo "$root"
}

# path_without NAME DIR: fill DIR with symlinks to every PATH executable but
# NAME, so PATH=DIR hides that one tool.
path_without() {
  local d f n pathdirs
  mkdir -p "$2" || { echo "HARNESS ERROR: could not create $2" >&2; exit 2; }
  IFS=: read -r -a pathdirs <<<"$PATH"
  for d in "${pathdirs[@]}"; do
    for f in "$d"/*; do
      n="${f##*/}"
      [[ -x "$f" && ! -d "$f" && "$n" != "$1" && ! -e "$2/$n" ]] || continue
      ln -s "$f" "$2/$n" || { echo "HARNESS ERROR: could not link $f" >&2; exit 2; }
    done
  done
}

# run ROOT [REF]: the SUT from inside ROOT/repo, as the workflows run it.
run() { ( cd "$1/repo" && bash "$SUT" ../dist ../bin "${2:-HEAD}" ) > "$WORK/out" 2>&1; echo $?; }

echo "verify-archive-binaries self-test"

# 1. Archives carry the bin/ bytes and no skills/ -> 0.
root=$(fixture same)
rc=$(run "$root")
if [[ "$rc" == 0 ]] && grep -q 'All archive binaries match bin/, darwin archives carry the signed, intact notifier, and no archive ships skills/' "$WORK/out"; then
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
  path_without sha256sum "$nosum"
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

# 6d. An archived bundle without Info.plist or its seal -> 1 (#4103).
for part in Info.plist _CodeSignature; do
  root=$(fixture "no-$part")
  rm -r "$root/stage/darwin_amd64/nightgauge-notifier.app/Contents/$part"
  pack "$root" darwin_amd64
  rc=$(run "$root")
  if [[ "$rc" == 1 ]] && grep -q "darwin_amd64.tar.gz carries nightgauge-notifier.app without Contents/$part" "$WORK/out"; then
    ok "archived notifier without $part -> exit 1"
  else
    bad "archived notifier without $part -> exit 1 (got $rc)"; cat "$WORK/out" >&2
  fi
done

# 6e. (macOS) a bundle tampered after signing fails codesign -> 1 (#4103).
if [[ "$DARWIN" == 1 ]]; then
  root=$(fixture tampered)
  printf '<!-- tampered -->\n' >> "$root/stage/darwin_arm64/nightgauge-notifier.app/Contents/Info.plist"
  pack "$root" darwin_arm64
  rc=$(run "$root")
  if [[ "$rc" == 1 ]] && grep -q 'darwin_arm64.tar.gz: codesign --verify --deep --strict failed' "$WORK/out" \
     && grep -q 'darwin_amd64.tar.gz notifier bundle verifies' "$WORK/out"; then
    ok "tampered notifier bundle -> exit 1 (codesign verify)"
  else
    bad "tampered notifier bundle -> exit 1 (got $rc)"; cat "$WORK/out" >&2
  fi

  # 6f. (macOS) an unsigned archived nightgauge beside a signed app -> 1.
  root=$(fixture team)
  for b in "$root/bin/nightgauge-darwin-amd64" "$root/stage/darwin_amd64/nightgauge"; do
    codesign --remove-signature "$b" || { echo "HARNESS ERROR: could not unsign fixture" >&2; exit 2; }
  done
  pack "$root" darwin_amd64
  rc=$(run "$root")
  if [[ "$rc" == 1 ]] \
     && grep -q "darwin_amd64.tar.gz: nightgauge-notifier.app is signed by team 'not set', nightgauge by 'none'" "$WORK/out"; then
    ok "notifier and nightgauge signed by different teams -> exit 1"
  else
    bad "team mismatch -> exit 1 (got $rc)"; cat "$WORK/out" >&2
  fi
else
  echo "  skip codesign cases (not macOS)"
  root=$(fixture notice)
  rc=$(run "$root")
  if [[ "$rc" == 0 ]] && grep -q 'notice: codesign checks skipped (not macOS)' "$WORK/out"; then
    ok "off macOS -> codesign skipped with a notice"
  else
    bad "off macOS notice (got $rc)"; cat "$WORK/out" >&2
  fi
fi

# 6g. A darwin bundle without its CFBundleIconFile resource -> 1 on every OS,
# ahead of any codesign verdict (#4110).
root=$(fixture noicon)
rm "$root/stage/darwin_arm64/nightgauge-notifier.app/Contents/Resources/nightgauge.icns"
pack "$root" darwin_arm64
rc=$(run "$root")
if [[ "$rc" == 1 ]] \
   && grep -q 'darwin_arm64.tar.gz carries nightgauge-notifier.app without its icon Contents/Resources/nightgauge.icns' "$WORK/out" \
   && ! grep -q 'darwin_arm64.tar.gz: codesign' "$WORK/out"; then
  ok "archived notifier without its icon -> exit 1"
else
  bad "archived notifier without its icon -> exit 1 (got $rc)"; cat "$WORK/out" >&2
fi

# 6h. The icon name comes from Info.plist, not a hardcoded file -> 0.
root=$(fixture renamed brand.icns)
rc=$(run "$root")
if [[ "$rc" == 0 ]] && grep -q 'All archive binaries match' "$WORK/out"; then
  ok "renamed icon present -> exit 0"
else
  bad "renamed icon present -> exit 0 (got $rc)"; cat "$WORK/out" >&2
fi

# 6i. A renamed icon missing from one darwin archive -> 1, naming it.
root=$(fixture renamedmissing brand.icns)
rm "$root/stage/darwin_amd64/nightgauge-notifier.app/Contents/Resources/brand.icns"
pack "$root" darwin_amd64
rc=$(run "$root")
if [[ "$rc" == 1 ]] && grep -q 'darwin_amd64.tar.gz carries nightgauge-notifier.app without its icon Contents/Resources/brand.icns' "$WORK/out"; then
  ok "renamed icon missing -> exit 1, naming it"
else
  bad "renamed icon missing -> exit 1 (got $rc)"; cat "$WORK/out" >&2
fi

# 6j/6k. Without plutil on PATH the XML reader runs: a renamed icon still
# passes, and a binary plist cannot be read -> 2. On Linux this is the only
# reader; on macOS it hides plutil so both readers are tested on every host.
noplutil="$WORK/noplutil-bin"
path_without plutil "$noplutil"
root=$(fixture noplutil brand.icns)
rc=$(PATH="$noplutil" run "$root")
if [[ "$rc" == 0 ]] && grep -q 'All archive binaries match' "$WORK/out"; then
  ok "no plutil on PATH, renamed icon -> exit 0 (XML reader)"
else
  bad "no plutil on PATH, renamed icon -> exit 0 (got $rc)"; cat "$WORK/out" >&2
fi
root=$(fixture bplist)
printf 'bplist00junk' > "$root/stage/darwin_arm64/nightgauge-notifier.app/Contents/Info.plist"
pack "$root" darwin_arm64
rc=$(PATH="$noplutil" run "$root")
if [[ "$rc" == 2 ]] && grep -q 'HARNESS ERROR: cannot read binary plist' "$WORK/out"; then
  ok "binary Info.plist without plutil -> exit 2 (HARNESS ERROR)"
else
  bad "binary Info.plist without plutil -> exit 2 (got $rc)"; cat "$WORK/out" >&2
fi

# 6l. A zero-byte icon fails like a missing one (-s, not -e) -> 1.
root=$(fixture emptyicon)
: > "$root/stage/darwin_arm64/nightgauge-notifier.app/Contents/Resources/nightgauge.icns"
pack "$root" darwin_arm64
rc=$(run "$root")
if [[ "$rc" == 1 ]] && grep -q 'darwin_arm64.tar.gz carries nightgauge-notifier.app without its icon' "$WORK/out"; then
  ok "zero-byte icon -> exit 1"
else
  bad "zero-byte icon -> exit 1 (got $rc)"; cat "$WORK/out" >&2
fi

# 6m. An Info.plist without CFBundleIconFile, or naming a path, -> 1 under
# both readers. '../Info.plist' exists, so only the name guard can catch it.
for variant in nokey traversal; do
  for reader in plutil xml; do
    root=$(fixture "$variant-$reader")
    plist="$root/stage/darwin_amd64/nightgauge-notifier.app/Contents/Info.plist"
    if [[ "$variant" == nokey ]]; then
      grep -v 'CFBundleIconFile\|nightgauge.icns' "$plist" > "$plist.new"
    else
      sed 's#<string>nightgauge.icns</string>#<string>../Info.plist</string>#' "$plist" > "$plist.new"
    fi
    mv "$plist.new" "$plist" || { echo "HARNESS ERROR: could not edit fixture plist" >&2; exit 2; }
    pack "$root" darwin_amd64
    if [[ "$reader" == xml ]]; then rc=$(PATH="$noplutil" run "$root"); else rc=$(run "$root"); fi
    if [[ "$rc" == 1 ]] && grep -q 'darwin_amd64.tar.gz: nightgauge-notifier.app Info.plist names no usable CFBundleIconFile' "$WORK/out"; then
      ok "Info.plist $variant ($reader reader) -> exit 1"
    else
      bad "Info.plist $variant ($reader reader) -> exit 1 (got $rc)"; cat "$WORK/out" >&2
    fi
  done
done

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
