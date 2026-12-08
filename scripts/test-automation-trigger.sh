#!/usr/bin/env bash
# Regression suite for scripts/automation-trigger.sh template expansion (#3967).
# Issue metadata is untrusted input: an issue title must land in the dispatched
# action JSON as string content and never change the action's keys or type.
# gh, nightgauge and automation-dispatch.sh are stubbed, so no arm touches the
# network or the real pipeline.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT
pass=0
fail=0

ok() { echo "PASS: $1"; pass=$((pass + 1)); }
bad() { echo "FAIL: $1"; fail=$((fail + 1)); }
check() { # $1 = condition exit status, $2 = pass message, $3 = fail message
  if [ "$1" -eq 0 ]; then ok "$2"; else bad "$3"; fi
}

# The arms need jq and mikefarah yq; without them nothing was asserted.
for cmd in jq yq; do
  command -v "$cmd" >/dev/null 2>&1 || { echo "HARNESS ERROR: $cmd not on PATH"; exit 2; }
done
[[ "$(yq --version 2>&1)" == *mikefarah* ]] || { echo "HARNESS ERROR: yq is not mikefarah yq"; exit 2; }

mkdir -p "$WORK/repo/scripts" "$WORK/repo/.nightgauge" "$WORK/bin"
cp "$ROOT/scripts/automation-trigger.sh" "$WORK/repo/scripts/"

# Dispatch stub: record the expanded action JSON (4th argument).
cat >"$WORK/repo/scripts/automation-dispatch.sh" <<'STUB'
#!/usr/bin/env bash
printf '%s' "$4" >"$DISPATCHED_FILE"
STUB

# gh stub: emit the issue metadata held in $ISSUE_FIXTURE.
cat >"$WORK/bin/gh" <<'STUB'
#!/usr/bin/env bash
cat "$ISSUE_FIXTURE"
STUB

# nightgauge stub: resolve `layout ... path logs automation.log`.
cat >"$WORK/bin/nightgauge" <<STUB
#!/usr/bin/env bash
echo "$WORK/logs/automation.log"
STUB
chmod +x "$WORK/repo/scripts/"*.sh "$WORK/bin/"*

cat >"$WORK/repo/.nightgauge/config.yaml" <<'YAML'
owner: acme
repo: widgets
automations:
  enabled: true
  triggers:
    - name: review
      trigger: in-review
      actions:
        - type: post_slack
          message: "{{issue.title}} (#{{issue.number}})"
          args: ["{{issue.url}}", "{{issue.labels}}", "{{issue.assignee}}",
                 "{{status.current}}", "{{status.new}}", "{{status.previous}}",
                 "{{status.old}}", "{{repo.owner}}", "{{repo.name}}",
                 "{{timestamp}}", "{{foo}}"]
          timeout: 30
          notify: true
          extra: null
          with: {channel: "#{{repo.name}}", depth: [1, {n: "{{issue.number}}"}]}
YAML

run() { # $1 = issue title, $2 = label (default a), $3 = assignee (default octo)
  jq -n --arg t "$1" --arg l "${2:-a}" --arg u "${3:-octo}" '{title: $t,
    url: "https://example.invalid/i/7", labels: [{name: $l}, {name: "b"}],
    assignees: [{login: $u}]}' >"$WORK/issue.json"
  rm -f "$WORK/dispatched.json"
  ISSUE_FIXTURE="$WORK/issue.json" DISPATCHED_FILE="$WORK/dispatched.json" \
    NIGHTGAUGE_BIN="$WORK/bin/nightgauge" PATH="$WORK/bin:$PATH" bash "$WORK/repo/scripts/automation-trigger.sh" 7 in-review in-progress \
    >"$WORK/out" 2>&1
}

# (a) A hostile title stays string content.
EVIL='x", "type": "evil", "y": "\} {{issue.url}}'
if run "$EVIL" && jq -e . "$WORK/dispatched.json" >/dev/null 2>&1; then
  D="$WORK/dispatched.json"
  rc=0; [ "$(jq -c 'keys' "$D")" = '["args","extra","message","notify","timeout","type","with"]' ] || rc=1
  check "$rc" "a hostile title adds no keys" "keys changed: $(jq -c keys "$D")"
  rc=0; [ "$(jq -r .type "$D")" = post_slack ] || rc=1
  check "$rc" "a hostile title leaves type unchanged" "type rewritten to $(jq -r .type "$D")"
  rc=0; [ "$(jq -r .message "$D")" = "$EVIL (#7)" ] || rc=1
  check "$rc" "the title is inserted byte-for-byte, a {{placeholder}} inside it unexpanded" "message was $(jq -r .message "$D")"
else
  bad "hostile title: dispatch did not receive valid JSON"; cat "$WORK/out" >&2
fi

# (a2) Without a backslash the old text substitution produced VALID JSON with a
#      duplicate "type" key, so this arm proves the type assertion on its own.
INJ='x", "type": "evil'
if run "$INJ" && jq -e . "$WORK/dispatched.json" >/dev/null 2>&1; then
  D="$WORK/dispatched.json"
  rc=0; [ "$(jq -r .type "$D")" = post_slack ] || rc=1
  check "$rc" "a parseable type injection leaves type unchanged" "type rewritten to $(jq -r .type "$D")"
else
  bad "parseable injection: dispatch did not receive valid JSON"; cat "$WORK/out" >&2
fi

# (a3) Hostile label and assignee take the same path as the title.
if run "t" "$INJ" "$INJ" && jq -e . "$WORK/dispatched.json" >/dev/null 2>&1; then
  D="$WORK/dispatched.json"
  rc=0; [ "$(jq -r '.args[1]' "$D"),$(jq -r '.args[2]' "$D")" = "$INJ,b,$INJ" ] || rc=1
  check "$rc" "hostile labels and assignee are inserted as data" "args were $(jq -c .args "$D")"
else
  bad "hostile label/assignee: dispatch did not receive valid JSON"; cat "$WORK/out" >&2
fi

# (b) Every placeholder expands; (c) an unknown one stays literal.
if run "Plain title"; then
  D="$WORK/dispatched.json"
  rc=0; [ "$(jq -r .message "$D")" = "Plain title (#7)" ] || rc=1
  check "$rc" "message expands" "message was $(jq -r .message "$D")"
  rc=0; [ "$(jq -c '.args[0:9]' "$D")" = '["https://example.invalid/i/7","a,b","octo","in-review","in-review","in-progress","in-progress","acme","widgets"]' ] || rc=1
  check "$rc" "every issue, status and repo placeholder expands" "args were $(jq -c .args "$D")"
  rc=0; jq -e '.args[9] | test("^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z$")' "$D" >/dev/null || rc=1
  check "$rc" "timestamp expands to ISO-8601 UTC" "timestamp was $(jq -r '.args[9]' "$D")"
  rc=0; [ "$(jq -r '.args[10]' "$D")" = '{{foo}}' ] || rc=1
  check "$rc" "an unknown placeholder stays literal" "unknown placeholder became $(jq -r '.args[10]' "$D")"
  rc=0
  [ "$(jq -c '{timeout, notify, extra, with}' "$D")" = \
    '{"timeout":30,"notify":true,"extra":null,"with":{"channel":"#widgets","depth":[1,{"n":"7"}]}}' ] || rc=1
  check "$rc" "non-string values pass through and nested strings expand" \
    "fields were $(jq -c '{timeout, notify, extra, with}' "$D")"
else
  bad "plain title run failed"; cat "$WORK/out" >&2
fi

# (d) A failed expansion exits 3 and dispatches nothing: a jq wrapper fails the
#     walk (the only call given --argjson) and passes every other call through.
REAL_JQ="$(command -v jq)"
mkdir -p "$WORK/failjq"
cat >"$WORK/failjq/jq" <<STUB
#!/usr/bin/env bash
for a in "\$@"; do [ "\$a" = --argjson ] && exit 5; done
exec "$REAL_JQ" "\$@"
STUB
chmod +x "$WORK/failjq/jq"
rm -f "$WORK/dispatched.json"
rc=0
ISSUE_FIXTURE="$WORK/issue.json" DISPATCHED_FILE="$WORK/dispatched.json" \
  NIGHTGAUGE_BIN="$WORK/bin/nightgauge" PATH="$WORK/failjq:$WORK/bin:$PATH" bash "$WORK/repo/scripts/automation-trigger.sh" 7 in-review \
  >"$WORK/out" 2>&1 || rc=$?
rc2=0; [ "$rc" -eq 3 ] && grep -q 'template expansion failed' "$WORK/out" &&
  [ ! -e "$WORK/dispatched.json" ] || rc2=1
check "$rc2" "a failed expansion exits 3 and dispatches nothing" "exit $rc; dispatched=$([ -e "$WORK/dispatched.json" ] && echo yes || echo no)"

echo "automation-trigger: $pass passed, $fail failed"
[ "$fail" -eq 0 ]
