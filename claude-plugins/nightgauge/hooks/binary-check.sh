#!/bin/bash
# SessionStart hook: the one visible warning per session when the gates cannot
# run, so the user knows the hooks are not enforcing them (#2765). guard.sh
# prints it and exits under `announce` when no nightgauge binary resolves; this
# script prints it when the binary is too old to know `hook pre-tool-use` and
# answers with its help text. Otherwise it prints nothing.
NIGHTGAUGE_HOOK_ON_MISSING_BINARY=announce
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
source "$SCRIPT_DIR/lib/guard.sh"
case "$("$NIGHTGAUGE_BINARY" hook pre-tool-use </dev/null 2>/dev/null)" in
  "" | "{"*) ;;
  *) _ng_announce "the nightgauge binary is older than the plugin" "$_ng_update_hint" ;;
esac
exit 0
