#!/usr/bin/env bash
# Count the git processes one Go test package spawns, grouped by argv shape.
#
# Usage: scripts/git-spawn-count.sh [package]   (default ./internal/orchestrator/)
#
# Method: resolve the real git first, then put a logging `git` wrapper at the
# front of PATH and run `go test -count=1 <package>`. The wrapper appends its
# argv (tab-separated) to a log and execs the real git. internal/gittest
# resolves git with exec.LookPath at init, so fixture spawns are counted too:
# the figures are "every git the test run started", not only production code.
#
# Shape: `-C <arg>` and `-c <arg>` pairs are dropped; the first remaining
# non-flag token (the subcommand) is kept, as is every token starting with
# `-`; values and paths are dropped. For example
# `git -C /tmp/x rev-parse --path-format=absolute --git-common-dir` has the
# shape `rev-parse --path-format=absolute --git-common-dir`.
#
# Prints `total: N` and the 25 most frequent shapes, then exits with the
# status of `go test`.
set -euo pipefail

pkg="${1:-./internal/orchestrator/}"

real_git="$(command -v git || true)"
if [ -z "$real_git" ]; then
  echo "git-spawn-count: git not found on PATH" >&2
  exit 2
fi

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
log="$work/spawns.log"
: >"$log"
mkdir "$work/bin"

cat >"$work/bin/git" <<EOF
#!/usr/bin/env bash
IFS=\$'\t'
printf '%s\n' "\$*" >>'$log'
exec '$real_git' "\$@"
EOF
chmod +x "$work/bin/git"

status=0
PATH="$work/bin:$PATH" go test -count=1 "$pkg" || status=$?

shapes="$work/shapes"
awk -F'\t' '{
  shape = ""; sub_seen = 0
  for (i = 1; i <= NF; i++) {
    if ($i == "-C" || $i == "-c") { i++; continue }
    if (substr($i, 1, 1) == "-") { shape = shape (shape == "" ? "" : " ") $i; continue }
    if (!sub_seen) { shape = shape (shape == "" ? "" : " ") $i; sub_seen = 1 }
  }
  print shape
}' "$log" >"$shapes"

echo "total: $(wc -l <"$log" | tr -d ' ')"
sort "$shapes" | uniq -c | sort -rn >"$work/ranked"
head -25 "$work/ranked"

exit "$status"
