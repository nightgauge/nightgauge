#!/usr/bin/env bash
#
# test-check-plugin-install-docs.sh — regression suite for
# scripts/check-plugin-install-docs.sh (#2759). Every arm runs a copy of the gate
# in a throwaway repository with a stub `claude`, so it needs no login or network.
#
# Run: bash scripts/test-check-plugin-install-docs.sh
# Also run by scripts/ci-local.sh and .github/workflows/lint.yml.
set -uo pipefail

REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
GATE="$REPO_ROOT/scripts/check-plugin-install-docs.sh"
PASS=0
FAIL=0
TMP=""
OUT=""

cleanup() {
  [ -n "$TMP" ] && rm -rf "$TMP"
  [ -n "$OUT" ] && rm -f "$OUT"
  return 0
}
trap cleanup EXIT
OUT="$(mktemp)" || { echo "HARNESS ERROR: mktemp failed."; exit 2; }

export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_SYSTEM=/dev/null

ADD='claude plugin marketplace add https://github.com/nightgauge/nightgauge.git#stable'
INSTALL='claude plugin install nightgauge@nightgauge-plugins'
GOOD="# Doc

go install github.com/nightgauge/nightgauge/cmd/nightgauge@latest
Then run nightgauge doctor.

\`\`\`bash
$ADD
$INSTALL
\`\`\`
"
# The prerequisites table and Linux recipe the static arms read (#3778).
# shellcheck disable=SC2016 # literal README text
PREREQS='| Tool | Minimum |
| ---- | ------- |
| **Claude Code** | 9.9.0 |
| **Go**          | 1.27.4 |
| **Node.js**     | 24 |

# or, with Go 1.27.4+ and $GOPATH/bin on PATH:

On Linux (amd64), keep the archive files together.

```bash
gh release download --pattern '"'"'*_linux_amd64.tar.gz'"'"'
tar -xzf nightgauge_*_linux_amd64.tar.gz -C ~/.local/share/nightgauge
```
'
GORELEASER='project_name: nightgauge
archives:
  - formats: [tar.gz]
    name_template: "{{ .ProjectName }}_{{ .Version }}_{{ .Os }}_{{ .Arch }}"
    files:
      - LICENSE

checksum:
  name_template: "checksums.txt"
'
MANIFEST_PATH="internal/adaptercompat/manifests/claude-headless.json"
MANIFEST_JSON='{"min_version":"9.9.0","max_tested":"9.9.9"}'

# The stub behaves as Claude Code did when observed: `add` clones the URL's ref
# through git, so a missing ref fails, and `install` needs an earlier `add`.
write_stub() {
  cat >"$TMP/bin/claude" <<'STUB'
#!/usr/bin/env bash
[ "${1:-}" != "--version" ] || [ -z "${STUB_VERSION_HANG:-}" ] || exec sleep 30
[ "${1:-}" = "--version" ] && { [ -z "${STUB_BROKEN:-}" ] || exit 1; echo "${STUB_VERSION:-9.9.9} (Claude Code)"; exit 0; }
c="$CLAUDE_CONFIG_DIR"
[ -z "${STUB_HANG:-}" ] || exec sleep 30
[ -z "${STUB_VALIDATE_CRASHES:-}" ] || [ "${2:-}" != validate ] || kill -KILL $$
case "$*" in
  "plugin marketplace add "*)
    git ls-remote --exit-code https://github.com/nightgauge/nightgauge.git stable >/dev/null ||
      { echo "Remote branch stable not found"; exit 1; }
    touch "$c/marketplace" ;;
  "plugin install "*)
    [ -f "$c/marketplace" ] || { echo 'Plugin "nightgauge" not found in marketplace'; exit 1; }
    [ -z "${STUB_INSTALL_FAILS:-}" ] || { echo "install failed"; exit 1; }
    case "$*" in
      *" --scope project")
        [ -n "${STUB_NO_PROJECT_SETTINGS:-}" ] || {
          mkdir -p .claude
          echo '{"enabledPlugins":{"nightgauge@nightgauge-plugins":true}}' >.claude/settings.json
        } ;;
    esac
    mkdir -p "$c/plugin/skills/a" "$c/plugin/hooks"
    [ -n "${STUB_NO_SKILLS:-}" ] || echo "[ok](ref.md) [web](https://x) [a](#b)" >"$c/plugin/skills/a/SKILL.md"
    echo ref >"$c/plugin/skills/a/ref.md"
    echo '{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"\"${CLAUDE_PLUGIN_ROOT}/hooks/h.sh\""}]}]}}' \
      >"$c/plugin/hooks/hooks.json"
    [ -n "${STUB_NO_HOOK:-}" ] || { echo : >"$c/plugin/hooks/h.sh"; chmod +x "$c/plugin/hooks/h.sh"; }
    [ -z "${STUB_BROKEN_LINK:-}" ] || ln -s missing-target "$c/plugin/skills/a/dangling"
    [ -z "${STUB_DANGLING_MD:-}" ] || echo "[x](../gone.md)" >>"$c/plugin/skills/a/SKILL.md" ;;
  "plugin validate --strict "*)
    if [ "${STUB_VALIDATE_FAILS:-}" = plugin ] && [[ "$4" == */claude-plugins/nightgauge ]]; then
      echo "hooks.json: unquoted command"; exit 1
    fi
    if [ "${STUB_VALIDATE_FAILS:-}" = root ] && [[ "$4" != */claude-plugins/nightgauge ]]; then
      echo "marketplace.json: invalid"; exit 1
    fi ;;
  "plugin list --json")
    [ -f "$c/plugin/skills/a/SKILL.md" ] || [ -d "$c/plugin" ] || { echo '[]'; exit 0; }
    if [ -n "${STUB_GONE_INSTALL_PATH:-}" ]; then
      printf '[{"id":"nightgauge@nightgauge-plugins","enabled":true,"installPath":"%s/gone"}]\n' "$c"
    elif [ -n "${STUB_NO_INSTALL_PATH:-}" ]; then
      printf '[{"id":"nightgauge@nightgauge-plugins","enabled":true}]\n'
    else
      printf '[{"id":"nightgauge@nightgauge-plugins","enabled":%s,"installPath":"%s/plugin"}]\n' \
        "${STUB_ENABLED:-true}" "$c"
    fi ;;
  *) echo "stub: unexpected: $*"; exit 1 ;;
esac
STUB
  chmod +x "$TMP/bin/claude"
  # The hang is a child of npm, not an exec: a timeout must end the whole tree.
  cat >"$TMP/bin/npm" <<'STUB'
#!/bin/sh
if [ -n "${STUB_NPM_INSTALLS:-}" ]; then
  while [ "$1" != --prefix ]; do shift; done
  mkdir -p "$2/bin"
  # The installed copy reports the pin, whatever the PATH stub reports.
  sed 's/{STUB_VERSION:-9.9.9}/{NO_SUCH_STUB:-9.9.9}/' "$(dirname "$0")/claude" >"$2/bin/claude"
  chmod +x "$2/bin/claude"
  exit 0
fi
[ -n "${STUB_NPM_HANG:-}" ] || exit 1
echo "$$" >"$STUB_NPM_HANG"
sleep 30
exit 1
STUB
  chmod +x "$TMP/bin/npm"
}

fixture() {
  [ -n "$TMP" ] && rm -rf "$TMP"
  TMP="$(mktemp -d)" || { echo "HARNESS ERROR: mktemp failed."; exit 2; }
  mkdir -p "$TMP/scripts" "$TMP/docs" "$TMP/bin" "$TMP/configs/claude" \
    "$TMP/claude-plugins/nightgauge/skills/a" "$TMP/internal/adaptercompat/manifests"
  echo "$MANIFEST_JSON" >"$TMP/$MANIFEST_PATH"
  echo 'go 1.27.4' >"$TMP/go.mod"
  echo 24 >"$TMP/.nvmrc"
  printf '%s' "$GORELEASER" >"$TMP/.goreleaser.yml"
  cp "$GATE" "$REPO_ROOT/scripts/install-npm-cli.sh" "$TMP/scripts/"
  echo x >"$TMP/claude-plugins/nightgauge/skills/a/SKILL.md"
  for d in README.md claude-plugins/nightgauge/README.md configs/claude/README.md; do
    printf '%s' "$GOOD" >"$TMP/$d"
  done
  printf '%s' "$PREREQS" >>"$TMP/README.md"
  echo 'Install from the [README Quick Start](../README.md#quick-start).' \
    >"$TMP/docs/GETTING_STARTED.md"
  echo ok >"$TMP/docs/TROUBLESHOOTING.md"
  echo ok >"$TMP/docs/TESTING.md"
  git -C "$TMP" init -q -b main
  git -C "$TMP" add -A
  git -C "$TMP" -c user.name=t -c user.email=t@t commit -qm one
  write_stub
}

# expect NAME EXIT PATTERN [ENV...] — run the gate; assert the exit and the output.
expect() {
  local name="$1" want="$2" pattern="$3" got
  shift 3
  env "$@" PATH="$TMP/bin:$PATH" bash "$TMP/scripts/check-plugin-install-docs.sh" >"$OUT" 2>&1
  got=$?
  if [ "$got" -eq "$want" ] && grep -q -- "$pattern" "$OUT"; then
    PASS=$((PASS + 1))
    echo "PASS: $name"
  else
    FAIL=$((FAIL + 1))
    echo "FAIL: $name (exit $got, wanted $want matching '$pattern')"
    sed 's/^/  /' "$OUT"
  fi
}

fixture
expect "valid docs pass" 0 "check-plugin-install-docs: OK"

fixture
expect "cached copy missing a hook script" 1 "cached hook hooks/h.sh is missing" STUB_NO_HOOK=1

fixture
expect "cached copy with a broken symlink" 1 "broken symlink skills/a/dangling" STUB_BROKEN_LINK=1

# The link resolves in the committed plugin, so the cache dropped its target.
fixture
echo gone >"$TMP/claude-plugins/nightgauge/skills/gone.md"
expect "cached skill with a dangling link" 1 "links to missing ../gone.md" STUB_DANGLING_MD=1

# Already broken in the source: not a packaging defect, not this check's concern.
fixture
expect "link broken in the source too is ignored" 0 "check-plugin-install-docs: OK" STUB_DANGLING_MD=1

fixture
sed -i.bak '/go install/d' "$TMP/README.md"
expect "missing binary step" 1 "README.md: no step installs"

fixture
sed -i.bak '/nightgauge doctor/d' "$TMP/claude-plugins/nightgauge/README.md"
expect "missing doctor step" 1 "nightgauge/README.md: no nightgauge doctor"

# A pointer doc that regrows an install command duplicates the README (#3777).
fixture
printf '%s' "$GOOD" >"$TMP/docs/GETTING_STARTED.md"
expect "pointer doc with install commands" 1 "GETTING_STARTED.md: pointer doc carries an install command"

# Each alternative of the pointer pattern must go red on its own.
for line in 'brew install --cask nightgauge/tap/nightgauge' \
  'go install github.com/nightgauge/nightgauge/cmd/nightgauge@latest' "$ADD" "$INSTALL"; do
  fixture
  echo "$line" >>"$TMP/docs/GETTING_STARTED.md"
  expect "pointer doc with only: $line" 1 "GETTING_STARTED.md: pointer doc carries"
done

fixture
echo '{"plugins": ["nightgauge"]}' >>"$TMP/docs/TESTING.md"
expect "plugins settings key" 1 'TESTING.md: documents the "plugins"'

fixture
echo 'extraKnownMarketplaces' >>"$TMP/docs/TROUBLESHOOTING.md"
expect "settings marketplace" 1 "TROUBLESHOOTING.md: documents a settings-based"

fixture
sed -i.bak '/marketplace add/d' "$TMP/README.md"
expect "install with no marketplace (the original failure)" 1 "not found in marketplace"

fixture
sed -i.bak 's/#stable/#main/' "$TMP/configs/claude/README.md"
expect "undocumented form" 1 "configs/claude/README.md: undocumented install form"

fixture
expect "install command fails" 1 "install failed" STUB_INSTALL_FAILS=1

fixture
expect "plugin not enabled" 1 "not installed and enabled" STUB_ENABLED=false

fixture
expect "plugin has no skills" 1 "installed plugin has 0 skills" STUB_NO_SKILLS=1

fixture
sed -i.bak 's/^claude plugin/  - claude plugin/' "$TMP/claude-plugins/nightgauge/README.md"
expect "no commands to run" 1 "nightgauge/README.md: no marketplace add command"

fixture
expect "claude unavailable is a harness error" 2 "HARNESS ERROR" STUB_BROKEN=1

fixture
expect "a hung claude is a harness error, not a hang" 2 "did not finish in 1s" \
  STUB_HANG=1 PLUGIN_INSTALL_TIMEOUT_SECS=1

# --- Provisioning is bounded (#3822) ----------------------------------------
# The timeout text matters: an unbounded npm hang also ends in exit 2, late,
# through the installer-failure message.
fixture
expect "a hung claude --version is a harness error" 2 \
  "HARNESS ERROR.*claude --version did not finish in 1s" \
  STUB_VERSION_HANG=1 PLUGIN_PROVISION_TIMEOUT_SECS=1

# 5s, not 1s: the version probe before it must finish on a loaded machine.
fixture
expect "a hung npm install is a harness error" 2 \
  "HARNESS ERROR.*installing Claude Code 9.9.9 did not finish in 5s" \
  STUB_VERSION=1.0.0 STUB_NPM_HANG="$TMP/npm.pid" PLUGIN_PROVISION_TIMEOUT_SECS=5

# expect_npm_dead NAME — the npm stub started and is gone. A killed npm is an
# orphan until init reaps it, so allow a few seconds.
expect_npm_dead() {
  local pid state="never started"
  pid="$(cat "$TMP/npm.pid" 2>/dev/null)"
  if [ -n "$pid" ]; then
    state="still running"
    for _ in $(seq 1 50); do
      kill -0 "$pid" 2>/dev/null || { state=dead; break; }
      sleep 0.1
    done
  fi
  if [ "$state" = dead ]; then
    PASS=$((PASS + 1))
    echo "PASS: $1"
  else
    FAIL=$((FAIL + 1))
    echo "FAIL: $1 (npm ${pid:-?} $state)"
  fi
}
expect_npm_dead "no npm outlives a timed-out install"

# Signal the gate's process group, as a terminal does, during a hung install.
# The launcher resets the signal: a suite run in the background ignores INT.
for sig in INT TERM HUP; do
  fixture
  died="$(STUB_VERSION=1.0.0 STUB_NPM_HANG="$TMP/npm.pid" PATH="$TMP/bin:$PATH" perl -e '
    my ($sig, $pidfile, @cmd) = @ARGV;
    my $pid = fork // die "fork: $!";
    if (!$pid) {
      setpgrp(0, 0);
      $SIG{$sig} = "DEFAULT";
      open STDOUT, ">", "/dev/null"; open STDERR, ">&", \*STDOUT;
      exec @cmd or exit 127;
    }
    for (1 .. 200) { last if -s $pidfile; select undef, undef, undef, 0.1 }
    kill $sig, -$pid;
    waitpid $pid, 0;
    print $? & 127 ? "signal " . ($? & 127) : "exit " . ($? >> 8);
  ' "$sig" "$TMP/npm.pid" bash "$TMP/scripts/check-plugin-install-docs.sh")"
  if [ "$died" = "signal $(kill -l "$sig")" ]; then
    PASS=$((PASS + 1))
    echo "PASS: $sig stops the gate"
  else
    FAIL=$((FAIL + 1))
    echo "FAIL: $sig stops the gate (got '$died')"
  fi
  expect_npm_dead "no npm outlives a gate stopped by $sig"
done

fixture
expect "the installed Claude Code is the one that runs" 0 "Claude Code 9.9.9 via npm --prefix" \
  STUB_VERSION=1.0.0 STUB_NPM_INSTALLS=1

for bad in 0 abc -1; do
  fixture
  expect "a provisioning limit of '$bad' is a harness error" 2 \
    "HARNESS ERROR.*timeout '$bad' is not a positive number" PLUGIN_PROVISION_TIMEOUT_SECS="$bad"
done

fixture
expect "a claude killed by a signal is not a pass" 1 "validate --strict .* failed" \
  STUB_VALIDATE_CRASHES=1

fixture
expect "strict validation refuses the plugin" 1 "hooks.json: unquoted command" \
  STUB_VALIDATE_FAILS=plugin

fixture
expect "strict validation refuses the marketplace" 1 "marketplace.json: invalid" \
  STUB_VALIDATE_FAILS=root

# The stub rejects any other form, so dropping --strict turns the valid case red.
fixture
sed -i.bak 's/plugin validate --strict/plugin validate/' "$TMP/scripts/check-plugin-install-docs.sh"
expect "the gate must pass --strict" 1 "stub: unexpected: plugin validate"

# A doc with both routes, like configs/claude/README.md.
add_project_route() {
  printf "\`\`\`bash\n%s --scope project\n%s --scope project\n\`\`\`\n" "$ADD" "$INSTALL" \
    >>"$TMP/configs/claude/README.md"
}

fixture
add_project_route
expect "user and project routes pass" 0 "check-plugin-install-docs: OK"

fixture
add_project_route
expect "project route writes no settings" 1 "project route did not write" \
  STUB_NO_PROJECT_SETTINGS=1

fixture
add_project_route
sed -i.bak '/marketplace add.*--scope project/d' "$TMP/configs/claude/README.md"
expect "project route cannot reuse the user route's marketplace" 1 "not found in marketplace"

fixture
add_project_route
sed -i.bak 's/--scope project/--scope projct/' "$TMP/configs/claude/README.md"
expect "mistyped scope" 1 "undocumented install form"

fixture
echo '{"extraKnownMarketplaces": {}}' >"$TMP/configs/claude/settings.json"
expect "shipped settings marketplace" 1 "configs/claude/settings.json: documents a settings-based"

fixture
expect "the run names the manifest's Claude Code version" 0 "Claude Code 9.9.9 via PATH claude"

# A PATH claude at another version is not the pinned one: fall back to
# scripts/install-npm-cli.sh (a failing npm stub here, so the check cannot run).
fixture
expect "PATH claude at another version falls back to the installer" 2 "@anthropic-ai/claude-code@9.9.9" \
  STUB_VERSION=1.0.0

fixture
echo '{"min_version":"9.9.0"}' >"$TMP/$MANIFEST_PATH"
expect "missing manifest pin is a harness error" 2 "HARNESS ERROR.*cannot read max_tested"

fixture
expect "no installPath is a harness error, not a violation" 2 "HARNESS ERROR.*no installPath" \
  STUB_NO_INSTALL_PATH=1

fixture
expect "an installPath that does not exist is a violation" 1 "installPath .*/gone does not exist" \
  STUB_GONE_INSTALL_PATH=1

fixture
echo '{"min_version":"9.9.0","max_tested":"npm:evil@1"}' >"$TMP/$MANIFEST_PATH"
expect "a malformed max_tested is a harness error" 2 "HARNESS ERROR.*not MAJOR.MINOR.PATCH"

fixture
expect "PATH claude at a longer version is not the pin" 2 "@anthropic-ai/claude-code@9.9.9" \
  STUB_VERSION=9.9.91

# --- Prerequisites arm (#3778) ----------------------------------------------
for row in 'Claude Code|9.9.0|9.8.0|claude-headless.json min_version' 'Go|1.27.4|1.26.0|go.mod' \
  'Node.js|24|22|.nvmrc'; do
  IFS='|' read -r tool good bad src <<<"$row"
  fixture
  sed -i.bak "s/^| \*\*$tool\*\* *| $good |/| **$tool** | $bad |/" "$TMP/README.md"
  expect "README $tool minimum drift" 1 \
    "VIOLATION: README.md: prerequisites table lists $tool minimum '$bad'; .*$src"
  fixture
  sed -i.bak "/^| \*\*$tool\*\*/d" "$TMP/README.md"
  expect "README with no $tool row" 1 "prerequisites table has no $tool minimum"
done

fixture
echo '{"min_version":"9.9.1","max_tested":"9.9.9"}' >"$TMP/$MANIFEST_PATH"
expect "manifest min_version drift" 1 "lists Claude Code minimum '9.9.0'; .*min_version is '9.9.1'"

fixture
echo 'go 1.28.0' >"$TMP/go.mod"
expect "go.mod drift" 1 "lists Go minimum '1.27.4'; go.mod go directive is '1.28.0'"

fixture
echo 26 >"$TMP/.nvmrc"
expect ".nvmrc drift" 1 "lists Node.js minimum '24'; .nvmrc is '26'"

fixture
echo v24 >"$TMP/.nvmrc"
expect ".nvmrc with a v prefix still matches" 0 "check-plugin-install-docs: OK"

fixture
sed -i.bak 's/with Go 1.27.4+/with Go 1.26+/' "$TMP/README.md"
expect "Quick Start Go floor drift" 1 "Quick Start says 'with Go 1.26+'"

fixture
sed -i.bak '/with Go 1.27.4+/d' "$TMP/README.md"
expect "Quick Start Go floor removed" 1 "Quick Start states no 'with Go X+' floor"

fixture
sed -i.bak 's/with Go 1.27.4+/with Go 2+/' "$TMP/README.md"
expect "single-component Quick Start Go floor" 1 "Quick Start says 'with Go 2+'"

fixture
echo lts/jod >"$TMP/.nvmrc"
expect "an .nvmrc alias is a harness error" 2 "HARNESS ERROR.*is not a version"

fixture
rm "$TMP/go.mod"
expect "missing go.mod is a harness error" 2 "HARNESS ERROR.*cannot read go.mod"

fixture
echo 'module x' >"$TMP/go.mod"
expect "go.mod with no go directive is a harness error" 2 "HARNESS ERROR.*no go directive"

fixture
rm "$TMP/.nvmrc"
expect "missing .nvmrc is a harness error" 2 "HARNESS ERROR.*cannot read .nvmrc"

fixture
echo '{"max_tested":"9.9.9"}' >"$TMP/$MANIFEST_PATH"
expect "missing min_version is a harness error" 2 "HARNESS ERROR.*cannot read min_version"

# --- Tarball arm (#3778) ----------------------------------------------------
fixture
sed -i.bak 's/{{ .Os }}_{{ .Arch }}/{{ .Os }}-{{ .Arch }}/' "$TMP/.goreleaser.yml"
expect "name_template drift" 1 \
  "glob '\*_linux_amd64.tar.gz' does not match .goreleaser.yml archive 'nightgauge_1.2.3_linux-amd64"

fixture
sed -i.bak 's/formats: \[tar.gz\]/formats: [zip]/' "$TMP/.goreleaser.yml"
expect "archive format drift" 1 "archives formats is 'zip'"

fixture
perl -pi -e 's/^    files:/    wrap_in_directory: true\n    files:/' "$TMP/.goreleaser.yml"
expect "wrapped archive" 1 "wrap_in_directory is true"

fixture
perl -pi -e 's/^    files:/    wrap_in_directory: false\n    files:/' "$TMP/.goreleaser.yml"
expect "an unwrapped archive passes" 0 "check-plugin-install-docs: OK"

fixture
perl -pi -e 's/^    name_template:.*\n//' "$TMP/.goreleaser.yml"
expect "no archive name_template is a harness error" 2 "HARNESS ERROR.*no name_template"

fixture
sed -i.bak 's/^archives:/releases:/' "$TMP/.goreleaser.yml"
expect "no archives block is a harness error" 2 "HARNESS ERROR.*no archives block"

fixture
sed -i.bak 's/^On Linux (amd64)/On Linux x86-64/' "$TMP/README.md"
expect "renamed Linux recipe" 1 "no Linux (amd64) install recipe"

fixture
sed -i.bak 's/_linux_amd64.tar.gz/_linux_x86_64.tar.gz/' "$TMP/README.md"
expect "README glob drift" 1 "Linux recipe names no linux/amd64 archive"

fixture
sed -i.bak 's/tar -xzf nightgauge_/tar -xzf nightgauge-/' "$TMP/README.md"
expect "one README glob drifts" 1 "glob 'nightgauge-\*_linux_amd64.tar.gz' does not match"

fixture
sed -i.bak 's/{{ .Version }}/{{ .Tag }}/' "$TMP/.goreleaser.yml"
expect "unknown name_template token is a harness error" 2 \
  "HARNESS ERROR.*unsupported name_template token"

fixture
sed -i.bak 's/keep the archive files together./the binary finds skills\/ beside it./' "$TMP/README.md"
expect "recipe claiming skills/ in the archive" 1 "carries skills/.*#3798"

echo "check-plugin-install-docs suite: $PASS passed, $FAIL failed"
[ "$FAIL" -eq 0 ]
