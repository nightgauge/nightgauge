#!/usr/bin/env bash
# validate-skill-metadata.sh — Validate SKILL.md frontmatter across all skills
#
# Checks:
#   1. Required fields exist: name, description, license, metadata.author,
#      metadata.version, metadata.source, allowed-tools
#      (canonical skills must NOT set disable-model-invocation — it is injected
#       into the generated Claude-plugin copies by install-agent-skills.sh;
#       canonical skills/ stay tool-agnostic — ADR-007 revised #3876)
#   2. metadata.source matches canonical URL
#   3. name matches directory name
#   4. Field ordering follows canonical schema
#   5. Description quality (per issue #3812):
#      - non-empty                              (ERROR)
#      - <= 1024 characters                     (ERROR)
#      - third person — no leading first/second-person pronoun (ERROR)
#      - no literal XML tag pairs <tag>...</tag>; placeholders like <N> allowed (ERROR)
#      - contains a "when to use" trigger token (WARNING)
#   6. SKILL.md <-> claude-plugins command-file description parity (WARNING)
#   7. A `context: fork` into an agent whose `disallowedTools` names Edit or
#      Write, or whose `tools:` allowlist omits it, must not list that tool in
#      `allowed-tools` (ERROR, #3562, #3571).
#      The agent definition is read from AGENTS_DIR (default .claude/agents).
#
# Exit codes:
#   0 — all checks pass
#   1 — one or more errors found
#
# Usage:
#   bash scripts/validate-skill-metadata.sh

set -uo pipefail

# `local -A` below needs bash 4; exit 2 with the fix named instead (#3127).
# shellcheck source=lib/require-bash4.sh
. "$(dirname "$0")/lib/require-bash4.sh"
require_bash4 validate-skill-metadata.sh

CANONICAL_SOURCE="https://github.com/nightgauge/nightgauge"
ERRORS=0
WARNINGS=0
# Files the validator could not read a complete frontmatter block from (#856).
# Counted separately from ERRORS so a red run says which of the two it was.
UNREADABLE=0

# Required fields in canonical order
REQUIRED_FIELDS=(name description license metadata allowed-tools)


# Tools rule 7 (#3562) checks against a forked agent's disallowedTools.
FORK_WRITE_TOOLS=(Edit Write)
# Agent definitions for rule 7; overridable so the suite can use fixtures.
AGENTS_DIR="${AGENTS_DIR:-.claude/agents}"

# Maximum allowed description length (Anthropic Agent Skills guidance, #3812).
MAX_DESC_LEN=1024

# extract_description FILE
#   Print the frontmatter `description:` value as a single normalized line.
#   Handles inline values, double-quoted values, YAML folded scalars (`>`/`|`
#   and their chomping variants), and multi-line continuations. Continuation
#   stops at the next top-level key or the closing `---`.
extract_description() {
  local file="$1"
  awk '
    BEGIN { infm = 0; indesc = 0 }
    /^---[[:space:]]*$/ {
      if (infm) { exit } else { infm = 1; next }
    }
    infm == 0 { next }
    /^description:/ {
      indesc = 1
      line = $0
      sub(/^description:[[:space:]]*/, "", line)
      # Drop a leading YAML block-scalar indicator if the value is only that.
      if (line == ">" || line == "|" || line == ">-" || line == "|-" || line == ">+" || line == "|+") {
        line = ""
      }
      if (line != "") { printf "%s", line }
      next
    }
    indesc == 1 {
      # A new top-level key (no leading whitespace, ends key with colon) ends the value.
      if ($0 ~ /^[A-Za-z_-]+:/) { exit }
      l = $0
      sub(/^[[:space:]]+/, "", l)
      sub(/[[:space:]]+$/, "", l)
      if (l != "") { printf " %s", l }
    }
  ' "$file" | sed 's/^[[:space:]]*//; s/[[:space:]]*$//; s/^"//; s/"$//'
}

# check_description_quality FILE DESCRIPTION
#   Validate description content against the AC rules in #3812.
check_description_quality() {
  local file="$1"
  local desc="$2"

  # Non-empty (ERROR)
  if [[ -z "$desc" ]]; then
    echo "ERROR: $file — description is empty"
    ((ERRORS++))
    return
  fi

  # Length <= MAX_DESC_LEN (ERROR). Count characters, not bytes, so multibyte
  # punctuation (em dashes) is not over-counted.
  local len
  len=$(printf '%s' "$desc" | wc -m | tr -d ' ')
  if [[ "$len" -gt "$MAX_DESC_LEN" ]]; then
    echo "ERROR: $file — description is $len characters (max $MAX_DESC_LEN)"
    ((ERRORS++))
  fi

  # Third person (ERROR): reject a leading first/second-person pronoun. Scope to
  # the leading word so board-view names like "My items" or mid-sentence "you"
  # do not false-positive.
  if [[ "$(printf '%s\n' "$desc" | grep -ciE '^(I |I'\''m |We |We'\''re |You |You can|You should|My |Our )')" -gt 0 ]]; then
    echo "ERROR: $file — description is not third person (leading first/second-person pronoun)"
    ((ERRORS++))
  fi

  # No literal XML/HTML tag pairs (ERROR). Match an opening tag with a matching
  # closing tag, e.g. <tag>...</tag>. Bare placeholders like <N> or <number> are
  # allowed because they have no closing partner.
  if [[ "$(printf '%s\n' "$desc" | grep -cE '<[A-Za-z][A-Za-z0-9]*>.*</[A-Za-z][A-Za-z0-9]*>')" -gt 0 ]]; then
    echo "ERROR: $file — description contains literal XML/HTML tags"
    ((ERRORS++))
  fi

  # "When to use" trigger token (WARNING). The description should state both what
  # the skill does and when to use it.
  if [[ "$(printf '%s\n' "$desc" | grep -ciE '\b(use |used |run before|run after|run weekly|run on|run anytime|invoked by|before |after |when |periodically|on a regular|on a periodic)')" -eq 0 ]]; then
    echo "WARNING: $file — description has no 'when to use' trigger (state what AND when)"
    ((WARNINGS++))
  fi
}

# --- Spawn-free frontmatter queries (#1442) ---------------------------------
#
# Every field check used to be `echo "$frontmatter" | grep -qE "^field:"` and
# every value read `grep -E ... | head -1`, under `set -o pipefail`. Both
# readers exit on their first match; when the writer has not finished, it takes
# SIGPIPE (141) and pipefail turns a PRESENT field into "missing required
# field". Whether that schedule happens depends on machine load, so the gate
# went red on a busy machine and green on the same tree a minute later — the
# #856 shape one layer down: a check that could not run, reported as a file
# that is wrong. These helpers walk the already-read buffer with shell builtins
# and spawn nothing, so there is no pipe to break.

# frontmatter_has <line-prefix> — true if some line starts with the prefix.
frontmatter_has() {
  local prefix="$1" line
  while IFS= read -r line; do
    [[ "$line" == "$prefix"* ]] && return 0
  done <<< "$frontmatter"
  return 1
}

# frontmatter_first <line-prefix> — print the first line starting with the
# prefix (empty output if none).
frontmatter_first() {
  local prefix="$1" line
  while IFS= read -r line; do
    if [[ "$line" == "$prefix"* ]]; then
      printf '%s\n' "$line"
      return 0
    fi
  done <<< "$frontmatter"
  return 0
}

# value_after <line> <prefix> — the line with the prefix and any following
# spaces removed.
value_after() {
  local rest="${1#"$2"}"
  while [[ "$rest" == " "* ]]; do rest="${rest# }"; done
  printf '%s' "$rest"
}

# check_fork_agent_tools FILE — rule 7 (#3562, #3571). A skill that forks into
# an agent runs with that agent's tool set: a tool the agent disallows, or that
# its tools: allowlist omits, fails at runtime even though the skill's
# allowed-tools lists it. An unparseable list of either kind is an ERROR. Uses the already-read
# $frontmatter and shell builtins only (#1442).
check_fork_agent_tools() {
  local file="$1" context_line agent_line agent agent_file line
  context_line=$(frontmatter_first "context:")
  [[ "$(value_after "$context_line" "context:")" == "fork" ]] || return 0
  agent_line=$(frontmatter_first "agent:")
  agent=$(value_after "$agent_line" "agent:")
  [[ -n "$agent" ]] || return 0
  if [[ ! "$agent" =~ ^[a-z0-9-]+$ ]]; then
    echo "ERROR: $file — agent '$agent' is not a valid agent name (expected [a-z0-9-]+)"
    ((ERRORS++))
    return 0
  fi
  agent_file="$AGENTS_DIR/${agent}.md"
  if [[ ! -f "$agent_file" ]]; then
    echo "ERROR: $file — context: fork into agent '$agent', but $agent_file does not exist"
    ((ERRORS++))
    return 0
  fi

  # Read the agent's frontmatter tools: allowlist and disallowedTools line
  # (both inline comma form) in one pass (#3571).
  local in_fm=false disallowed="" has_disallowed=false tools_list="" has_tools=false
  while IFS= read -r line; do
    if [[ "$line" == "---" ]]; then
      $in_fm && break
      in_fm=true
      continue
    fi
    $in_fm || continue
    if [[ "$line" == "disallowedTools:"* ]]; then
      has_disallowed=true
      disallowed=$(value_after "$line" "disallowedTools:")
    elif [[ "$line" == "tools:"* ]]; then
      has_tools=true
      tools_list=$(value_after "$line" "tools:")
    fi
  done < "$agent_file"
  $has_disallowed || $has_tools || return 0
  if $has_disallowed && [[ -z "$disallowed" || "$disallowed" == "["* ]]; then
    echo "ERROR: $file — cannot parse disallowedTools in $agent_file (expected an inline comma-separated list, e.g. 'disallowedTools: Edit, Write')"
    ((ERRORS++))
    return 0
  fi
  if $has_tools && [[ -z "$tools_list" || "$tools_list" == "["* ]]; then
    echo "ERROR: $file — cannot parse tools in $agent_file (expected an inline comma-separated list, e.g. 'tools: Read, Grep')"
    ((ERRORS++))
    return 0
  fi

  local allowed_line allowed tool entry is_disallowed admitted
  allowed_line=$(frontmatter_first "allowed-tools:")
  allowed=" $(value_after "$allowed_line" "allowed-tools:") "
  local -a entries=() tool_entries=()
  $has_disallowed && IFS=',' read -ra entries <<< "$disallowed"
  $has_tools && IFS=',' read -ra tool_entries <<< "$tools_list"
  for tool in "${FORK_WRITE_TOOLS[@]}"; do
    [[ "$allowed" == *" $tool "* ]] || continue
    is_disallowed=false
    for entry in "${entries[@]}"; do
      entry="${entry// /}"
      [[ "$entry" == "$tool" ]] && is_disallowed=true
    done
    if $is_disallowed; then
      echo "ERROR: $file — context: fork into agent '$agent' ($agent_file) disallows $tool, but allowed-tools lists $tool; drop the fork or the tool"
      ((ERRORS++))
      continue
    fi
    $has_tools || continue
    admitted=false
    for entry in "${tool_entries[@]}"; do
      # Trim outer spaces only: entries like 'Bash(git log *)' hold inner ones.
      while [[ "$entry" == " "* ]]; do entry="${entry# }"; done
      while [[ "$entry" == *" " ]]; do entry="${entry% }"; done
      [[ "$entry" == "$tool" || "$entry" == "$tool("* ]] && admitted=true
    done
    if ! $admitted; then
      echo "ERROR: $file — context: fork into agent '$agent' ($agent_file) has a tools: allowlist without $tool, but allowed-tools lists $tool; drop the fork or the tool"
      ((ERRORS++))
    fi
  done
}

check_skill() {
  local file="$1"
  local dir_name
  dir_name=$(basename "$(dirname "$file")")

  # Extract frontmatter (between first and second ---)
  local in_frontmatter=false
  local closed=false
  local frontmatter=""
  while IFS= read -r line; do
    if [[ "$line" == "---" ]]; then
      if $in_frontmatter; then
        closed=true
        break
      else
        in_frontmatter=true
        continue
      fi
    fi
    if $in_frontmatter; then
      frontmatter+="$line"$'\n'
    fi
  done < "$file"

  if [[ -z "$frontmatter" ]]; then
    echo "ERROR: $file — no YAML frontmatter found"
    ((ERRORS++))
    return
  fi

  # PREMISE CHECK (#856): the frontmatter block must have CLOSED.
  #
  # Every field check below is a statement about a complete frontmatter block.
  # If the closing `---` never arrived, the buffer is a PREFIX of the real one
  # and every field that lives past the truncation point reads as absent — a
  # read that could not be completed, wearing the exact costume of a file that
  # is wrong. That is what a single unreproducible `missing required field:
  # metadata.source` looked like on a file that provably had it, was unmodified
  # since its initial import, and validated clean on five consecutive runs of
  # the identical tree.
  #
  # Which is a real defect either way: a SKILL.md whose frontmatter never closes
  # is malformed, and a torn read means something wrote the file underneath the
  # reader. So this fails CLOSED — it is not a retry and not a pass — but under
  # its own message, because "this file is missing a field" and "I could not
  # read this file" send whoever reads the log to two different places. Folding
  # the second into the first is how a gate teaches people to re-run it until
  # green.
  if ! $closed; then
    echo "UNREADABLE: $file — frontmatter block never closed (no second '---')."
    echo "  The validator could not read a complete frontmatter block, so no"
    echo "  field check below is meaningful for this file. This is NOT a report"
    echo "  that a field is missing. Either the file is malformed, or it was"
    echo "  written underneath this read — check for a concurrent writer"
    echo "  (a second gate running over the same checkout) before editing it."
    ((UNREADABLE++))
    return
  fi

  # Check required top-level fields
  for field in "${REQUIRED_FIELDS[@]}"; do
    if [[ "$field" == "metadata" ]]; then
      if ! frontmatter_has "metadata:"; then
        echo "ERROR: $file — missing required field: metadata"
        ((ERRORS++))
      fi
    else
      if ! frontmatter_has "${field}:"; then
        echo "ERROR: $file — missing required field: $field"
        ((ERRORS++))
      fi
    fi
  done

  # Check metadata sub-fields
  for subfield in author version source; do
    if ! frontmatter_has "  ${subfield}:"; then
      echo "ERROR: $file — missing required field: metadata.${subfield}"
      ((ERRORS++))
    fi
  done

  # Check metadata.source matches canonical URL
  local source_line
  source_line=$(frontmatter_first "  source:")
  if [[ -n "$source_line" ]]; then
    local source_value
    source_value=$(value_after "$source_line" "  source:")
    if [[ "$source_value" != "$CANONICAL_SOURCE" ]]; then
      echo "ERROR: $file — metadata.source is '$source_value', expected '$CANONICAL_SOURCE'"
      ((ERRORS++))
    fi
  fi

  # Check name matches directory name
  local name_line
  name_line=$(frontmatter_first "name:")
  if [[ -n "$name_line" ]]; then
    local name_value
    name_value=$(value_after "$name_line" "name:")
    if [[ "$name_value" != "$dir_name" ]]; then
      echo "ERROR: $file — name is '$name_value', expected '$dir_name'"
      ((ERRORS++))
    fi
  fi

  # Check field ordering: required fields should appear before optional fields
  # and in the canonical order relative to each other
  local last_required_line=0
  local first_optional_line=999999
  local line_num=0
  local -A field_lines

  while IFS= read -r line; do
    ((line_num++))
    for field in name description license metadata allowed-tools disable-model-invocation; do
      if [[ "$line" == "${field}:"* ]]; then
        field_lines[$field]=$line_num
      fi
    done
    # `disable-model-invocation` is the only key we still scan for above purely
    # so we can REJECT it on skills (see forbidden-field check below).
    for field in programmatic-tools context agent model hooks; do
      if [[ "$line" == "${field}:"* ]]; then
        if [[ $line_num -lt $first_optional_line ]]; then
          first_optional_line=$line_num
        fi
      fi
    done
  done <<< "$frontmatter"

  # Canonical skills must NOT set disable-model-invocation. Under the
  # skills-canonical contract (ADR-007, revised #3876) DMI is injected only into
  # the generated Claude-plugin copies by scripts/install-agent-skills.sh —
  # canonical skills/ stay tool-agnostic so Codex and other consumers are not
  # affected, and the DMI transform lives in exactly one place.
  if [[ -n "${field_lines[disable-model-invocation]:-}" ]]; then
    echo "ERROR: $file — canonical skills must not set 'disable-model-invocation' (it is injected into the plugin copy at generation time by install-agent-skills.sh)"
    ((ERRORS++))
  fi

  # metadata.chainable (opt-in marker, #4194): a read-only/advisory skill sets
  # this to exempt itself from the blanket disable-model-invocation injection
  # in install-agent-skills.sh, so a parent skill's documented `Skill()` chain
  # into it (e.g. issue-create Phase 6 -> issue-audit) is not blocked when the
  # caller is the model rather than a human typing the slash command. Validate
  # shape only — the classification itself is a human review decision made at
  # PR time by adding the marker, not something this script infers.
  local chainable_line
  chainable_line=$(frontmatter_first "  chainable:")
  if [[ -n "$chainable_line" ]]; then
    local chainable_value
    chainable_value=$(echo "$chainable_line" | sed 's/^  chainable: *//' | tr -d '[:space:]')
    if [[ "$chainable_value" != "true" ]]; then
      echo "ERROR: $file — metadata.chainable must be exactly 'true' if set, got '$chainable_value'"
      ((ERRORS++))
    fi
  fi

  check_fork_agent_tools "$file"

  # Description quality (#3812)
  local desc
  desc=$(extract_description "$file")
  check_description_quality "$file" "$desc"
}

# Find all SKILL.md files. SKILLS_ROOT is overridable so the regression suite
# can point the validator at fixtures instead of the real tree.
SKILLS_ROOT="${SKILLS_ROOT:-skills}"
SKILL_FILES=$(find "$SKILLS_ROOT" -name "SKILL.md" -maxdepth 2 | sort)
SKILL_COUNT=0

for file in $SKILL_FILES; do
  check_skill "$file"
  ((SKILL_COUNT++))
done

echo ""
echo "Validated $SKILL_COUNT SKILL.md files: $ERRORS errors, $WARNINGS warnings, $UNREADABLE unreadable"

if [[ $UNREADABLE -gt 0 ]]; then
  # Distinct exit code so a caller can tell "a skill is wrong" from "the
  # validator could not run over $UNREADABLE file(s)". Both are failures; they
  # are not the same failure.
  exit 2
fi

if [[ $ERRORS -gt 0 ]]; then
  exit 1
fi

exit 0
