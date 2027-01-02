#!/bin/bash
# PreToolUse gate for Bash, Edit and Write: every check in one process.
# Safety gate: deny in an opted-in repository when the binary is missing (#2765).
#
# The binary's answer is read here instead of `exec`ing it, because Claude Code
# runs the tool call after any failure that is not exit 2, and ignores stdout
# that is not JSON:
#   - a binary that fails becomes exit 2, which blocks on every Claude Code version;
#   - a binary older than this plugin answers an unknown hook verb with its help
#     text and exit 0, which would read as "allowed".
# A timeout kills this script before it can answer; hooks.json sets
# "onFailure": "block" for that.
NIGHTGAUGE_HOOK_ON_MISSING_BINARY=gate
source "${BASH_SOURCE[0]%/*}/lib/guard.sh"
decision="$("$NIGHTGAUGE_BINARY" hook pre-tool-use)"
code=$?
if [ "$code" -ne 0 ]; then
  echo "Nightgauge: the safety gate failed (exit $code), so this call was blocked without being checked. Try it again; if it keeps failing, run 'nightgauge doctor'." >&2
  exit 2
fi
case "$decision" in
  "") ;;
  "{"*) printf '%s\n' "$decision" ;;
  *) _ng_gate_cannot_run "the nightgauge binary is older than the plugin" "$_ng_update_hint" ;;
esac
exit 0
