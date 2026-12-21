# Produce Plan File and Knowledge Base Enrichment (Phases 4, 5.5)

This reference carries the procedural detail for writing the plan file (Phase 4)
and enriching the knowledge base after planning (Phase 5.5). Follow the section
matching the phase you are currently in. The intervening Phase 5 (Write Planning
Context) stays inline in `SKILL.md` because it is the downstream output
contract.

## Contents

- [Phase 4: Produce Plan File](#phase-4-produce-plan-file)
- [Phase 5.5: Knowledge Base Enrichment](#phase-55-knowledge-base-enrichment)

## Phase 4: Produce Plan File

**Before writing the plan, re-check the issue's premise against the tree.**
issue-pickup records a `Premise check:` line in its requirements; planning is the
last stage that can act on a false one cheaply, and the first that will encode it
into an implementation the next two stages execute. Verify each factual claim the
issue makes about this repository — a named symbol, file, sweep, config key, or
"X already does Y" — with one `grep`/`rg` per claim. Observed misses: an issue
asking to delete a one-shot migration sweep that had **never been built**; an
issue asserting a failure category already classified an auth error when it
actually fell through to `CatUnknown` (which was the real defect); an issue
offering "build it or delete it" where building was architecturally impossible —
a CI cron cannot read a gitignored, local-only queue file — so one branch of the
fork did not exist.

When the premise is false, **plan the smaller correct thing and say so.** The
plan MUST then carry a `## Premise Correction` section naming the claim, what the
tree actually shows, and what the scope became. Do not silently plan the issue as
written, and do not stall waiting for the issue to be rewritten.

Write a concise plan that includes:

- Problem summary and scope boundaries — including any premise correction above
- Assumptions and constraints
- Files likely to change (existing + new)
- Files to read — existing files that feature-dev should pre-load at the start
  of implementation for context (imports, patterns, types)
- Step-by-step implementation plan
- Test/validation plan
- Integration points — for each new service, export, or data producer:
  - **Consumers**: who imports/calls it and what they do with the result
  - **Producers**: what existing data/services the new code depends on
  - **Wiring verification**: consumer code modified in THIS PR, or tracked in
    dependent issue #NNN
- Risks and mitigations
- Explicit out-of-scope items. Record each **actionable** entry (concrete
  follow-up work) as discovered work per
  [Record vs. Backtrack](https://github.com/nightgauge/nightgauge/blob/main/docs/FEEDBACK_LOOPS.md#record-vs-backtrack-deferrable-discovered-work),
  and append the printed `dw-` id to the plan entry so the two cross-reference.
  Pure boundary statements ("no UI changes") and work already tracked by an
  issue are not recorded. Whenever the plan knows the files a follow-up would
  change, name each with `--candidate-file`, so the materializer can fold the
  follow-up into an open issue in the same subsystem.

```bash
ISSUE_NUMBER="${NIGHTGAUGE_ISSUE_NUMBER:-$(git branch --show-current | sed -n 's#^[^/]*/\([0-9]*\)-.*#\1#p')}"
: "${ISSUE_NUMBER:?set NIGHTGAUGE_ISSUE_NUMBER or check out the issue branch}"
"${NIGHTGAUGE_BIN:-nightgauge}" discovered-work record --issue "$ISSUE_NUMBER" \
  --source-stage feature-planning \
  --summary "Add pagination to the discovered-work list command" \
  --evidence "Out of Scope in the #$ISSUE_NUMBER plan: list output is unbounded" \
  --suggested-type feature --suggested-priority low --suggested-size S \
  --candidate-file cmd/nightgauge/discovered_work.go \
  || echo "discovered work not recorded (non-fatal)"
```

Plans that create new services or exports without documented consumers in the
"Integration points" section are considered incomplete. If no consumer exists
yet, the plan must explicitly state this and reference a tracking issue.

**When IS_REVISION=true** (feedback context was loaded in Phase 0), the plan
file MUST additionally include:

```markdown
# PLAN.md — Attempt {revision_count + 1}
```

as the document title (instead of `# PLAN.md`), and a section:

```markdown
## What the Previous Plan Got Wrong
```

listing specific corrections keyed to each feedback evidence string. This
section is mandatory — omitting it causes quality review to fail.

**When `RECALL_HIT_COUNT > 0`** (Phase 3.7 found prior decisions), include a
`## Prior Decisions` section **before** `## Implementation Plan`. Format:

```markdown
## Prior Decisions

The following decisions from prior issues are relevant to this plan. The
implementation MUST respect these decisions unless there is a documented reason
to diverge.

| Rank | Issue | Path                 | Key Decision                  |
| ---- | ----- | -------------------- | ----------------------------- |
| 1    | #NNN  | path/to/decisions.md | Brief summary of the decision |
```

Fill each row from the `RECALL_HITS` array (rank, issue_number, path, first
sentence of snippet). If `RECALL_HIT_COUNT=0`, omit this section entirely.

The plan must be implementation-ready and specific enough for
`/nightgauge-feature-dev`. Store it as `{N}-<slug>.md` in the clone's plans
directory through the binary, and do not write `PLAN.md` at repository root.
Never write under the git directory by path: draft the plan in a temp file
outside the repository (or pipe it on stdin), then hand it over:

```bash
ISSUE_NUMBER="${NIGHTGAUGE_ISSUE_NUMBER:-$(git branch --show-current | sed -n 's#^[^/]*/\([0-9]*\)-.*#\1#p')}"
: "${ISSUE_NUMBER:?set NIGHTGAUGE_ISSUE_NUMBER or check out the issue branch}"
# PLAN_DRAFT is the temp file the plan was drafted in, e.g. /tmp/plan-${ISSUE_NUMBER}.md
PLAN_FILE=$("${NIGHTGAUGE_BIN:-nightgauge}" layout write plans "${ISSUE_NUMBER}-<slug>.md" --from "$PLAN_DRAFT")
echo "Plan written: $PLAN_FILE" # the absolute path planning-{N}.json records as plan_file
```

## Phase 5.5: Knowledge Base Enrichment

**PURPOSE**: Enrich the scaffolded `PRD.md` with detailed requirements, approach
rationale, and scope boundaries determined during planning. Populate
`decisions.md` with key design decisions in ADR block format. This builds the
living knowledge base that feature-dev and future maintainers will use.

**Deferred scaffolding**: When `knowledge_path` is null or unset BUT
`knowledge.enabled` is true in `.nightgauge/config.yaml`, issue-pickup
deferred scaffolding because the issue body had no extractable sections. In this
case, feature-planning MUST scaffold the knowledge directory itself before
enriching, since planning has the richest context available. Use the same
directory naming convention: `.nightgauge/knowledge/features/{N}-{slug}/`.

**Skip when knowledge is disabled**: If `knowledge.enabled` is false in config
AND `knowledge_path` is null, silently skip to Phase 6.

**Decisions.md validation gate**: After enriching `decisions.md`, the skill
calls `nightgauge knowledge validate <issue>` when `knowledge.require_decisions: true`
is set in `.nightgauge/config.yaml`. If the plan contains 2+ distinct tradeoff
keywords (loaded from `configs/knowledge-tradeoff-keywords.yaml`) but `decisions.md`
lacks a valid ADR block, planning fails with a clear error pointing to the tradeoff
locations and an ADR template. To disable this gate: set `knowledge.require_decisions: false`.

**PRD.md enrichment rules**:

The scaffolded PRD is the single source of truth for the issue — enrich its
seeded sections **in place**, do NOT append a parallel "Planning Detail" section
and do NOT create separate TRD/QRD files. Technical requirements live in
`## Technical Approach` (the embedded TRD); quality and non-functional
requirements live in `## Quality & Non-Functional Requirements` (the embedded
QRD).

- Preserve the `## Summary`, `## User Story`, and `## Acceptance Criteria`
  sections written by issue-pickup (refine wording only if the plan clarified
  them; never delete acceptance criteria).
- Replace the placeholder comment under `## Technical Approach` with the design:
  approach rationale, key components/files, data flow, and constraints. Add
  `### Files to Change` and `### Key Constraints` subsections here when useful.
- Replace the placeholder comment under `## Quality & Non-Functional
Requirements` with the test strategy (unit/integration/e2e) plus any
  performance, security, accessibility, or reliability budgets. Write "None
  beyond the acceptance criteria" when there are genuinely none.
- Replace the placeholder comment under `## Out of Scope` with the scope
  boundaries the plan established. Actionable entries carry the `dw-` id recorded in
  Phase 4; do not record them a second time.

**decisions.md format** (ADR block — one block per key decision):

```markdown
## ADR-001: [Decision Title]

**Status**: Proposed
**Context**: [Background and constraints that led to this decision]
**Decision**: [What was decided and why]
**Consequences**: [Expected impact, trade-offs, and follow-up actions]
```

### Decision Categories

Look for decisions in these categories and capture at least one per plan:

- **Architecture**: how components are structured or decomposed
- **Data model**: schema choices, field types, normalization decisions
- **Integration**: which existing service/API to reuse vs. build new
- **Format/protocol**: file format, serialization, naming convention choices
- **Scope boundary**: what was explicitly deferred and why
- **Algorithm/approach**: chosen implementation strategy when multiple existed

If a plan has no meaningful decisions (e.g. single-line bug fix), write one
entry explaining why no architectural choices were required.

```bash
ISSUE_NUMBER="${NIGHTGAUGE_ISSUE_NUMBER:-$(git branch --show-current | sed -n 's#^[^/]*/\([0-9]*\)-.*#\1#p')}"
: "${ISSUE_NUMBER:?set NIGHTGAUGE_ISSUE_NUMBER or check out the issue branch}"
KNOWLEDGE_PATH=$(jq -r '.knowledge_path // empty' "$("${NIGHTGAUGE_BIN:-nightgauge}" layout path pipeline issue-${ISSUE_NUMBER}.json)" 2>/dev/null)

# Deferred scaffolding: if issue-pickup skipped because the issue body had no
# extractable sections, scaffold now — planning has the richest context.
if [ -z "$KNOWLEDGE_PATH" ] || [ ! -d "$KNOWLEDGE_PATH" ]; then
  # Check if knowledge is enabled in config
  # Absent means ON (ADR-020) — only an explicit `false` opts out.
  KNOWLEDGE_ENABLED=$(python3 -c "
import yaml, sys
try:
  cfg = yaml.safe_load(open('.nightgauge/config.yaml'))
  print('false' if cfg.get('knowledge', {}).get('enabled') is False else 'true')
except: print('true')
" 2>/dev/null || echo "true")

  if [ "$KNOWLEDGE_ENABLED" = "true" ]; then
    # Scaffold through the binary, never by hand. It owns the directory name,
    # the templates AND the frontmatter contract every entry must carry; a
    # shell copy of any of the three drifts the moment the contract changes,
    # and an entry written without a `type` is blocked at merge by
    # `knowledge validate --conformance`.
    SCAFFOLD_JSON=$("${NIGHTGAUGE_BIN:-nightgauge}" knowledge scaffold \
      --issue-number "$ISSUE_NUMBER" \
      --title "$TITLE" \
      --json 2>/dev/null) || SCAFFOLD_JSON=""
    if [ -n "$SCAFFOLD_JSON" ]; then
      KNOWLEDGE_PATH=$(printf '%s\n' "$SCAFFOLD_JSON" | jq -r '.knowledge_path // empty')
      echo "Knowledge directory scaffolded by feature-planning (deferred from issue-pickup): $KNOWLEDGE_PATH"
    else
      echo "WARNING: nightgauge knowledge scaffold unavailable — skipping deferred scaffolding." >&2
      KNOWLEDGE_PATH=""
    fi
  fi
fi

if [ -n "$KNOWLEDGE_PATH" ] && [ -d "$KNOWLEDGE_PATH" ]; then
  PRD_FILE="${KNOWLEDGE_PATH}/PRD.md"
  DECISIONS_FILE="${KNOWLEDGE_PATH}/decisions.md"
  TODAY=$(date -u +%Y-%m-%d)

  # The binary's scaffold already wrote PRD.md and decisions.md, each with the
  # frontmatter contract. Do NOT re-create them here with a heredoc: a shell
  # copy of the templates emits no `type` and no `generated`, which the
  # conformance check rejects at merge, and it silently forks the two
  # scaffolding paths.
  if [ ! -f "$PRD_FILE" ] || [ ! -f "$DECISIONS_FILE" ]; then
    echo "WARNING: expected scaffolded entries at $KNOWLEDGE_PATH; re-running the scaffolder." >&2
    "${NIGHTGAUGE_BIN:-nightgauge}" knowledge scaffold --issue-number "$ISSUE_NUMBER" --title "$TITLE" >/dev/null 2>&1 || true
  fi

  # --- Enrich PRD.md (in place) ---
  # AI: Do NOT append a new section. Edit the seeded PRD in place, replacing the
  # TODO placeholder comments with real planning content. Per the enrichment
  # rules above:
  #   - ## Technical Approach (embedded TRD): approach rationale, key
  #     components/files, data flow, constraints. Add ### Files to Change and
  #     ### Key Constraints subsections here when useful.
  #   - ## Quality & Non-Functional Requirements (embedded QRD): test strategy
  #     plus any performance/security/accessibility/reliability budgets, or
  #     "None beyond the acceptance criteria".
  #   - ## Out of Scope: the scope boundaries established during planning.
  # Preserve ## Summary, ## User Story, and ## Acceptance Criteria.
  echo "PRD.md ready for in-place enrichment: $PRD_FILE (fill Technical Approach, Quality & NFRs, Out of Scope)"

  # --- Populate decisions.md ---
  # Write key decisions from planning as ADR blocks.
  # AI: Replace the placeholder text below with actual decisions from your planning.
  # Add one ## ADR-NNN block per key decision. Do NOT leave placeholder text — replace it.
  # The validator requires at least one ADR block with Status, Context, Decision,
  # and Consequences fields when the plan contains 2+ tradeoff keywords.
  cat >> "$DECISIONS_FILE" << 'DECEOF'

## ADR-001: [Decision Title — replace this placeholder]

**Status**: Proposed
**Context**: [Background and constraints that led to this decision — replace this placeholder]
**Decision**: [What was decided and why — replace this placeholder]
**Consequences**: [Expected impact, trade-offs, and follow-up actions — replace this placeholder]
DECEOF

  echo "decisions.md populated: $DECISIONS_FILE"

  # Resolve the Go binary once; both the provenance stamp below and the
  # tradeoff gate further down use it.
  BINARY="${NIGHTGAUGE_BIN:-}"
  [ -n "$BINARY" ] && [ ! -x "$BINARY" ] && BINARY=""
  [ -z "$BINARY" ] && BINARY=$(command -v nightgauge 2>/dev/null || echo "")
  # Per-user shim (#2928, guard.sh 3a); on Darwin codesign follows its symlinks to the target.
  NG_SHIM="$HOME/.nightgauge/bin/nightgauge"
  [ -z "$BINARY" ] && [ -f "$NG_SHIM" ] && [ -x "$NG_SHIM" ] && { [ "$(uname -s)" != Darwin ] || \
    codesign --verify --strict '-R=anchor apple generic and certificate 1[field.1.2.840.113635.100.6.2.6] exists and certificate leaf[field.1.2.840.113635.100.6.1.13] exists and certificate leaf[subject.OU] = "RZJPN7Y7BG"' "$NG_SHIM" >/dev/null 2>&1; } && BINARY="$NG_SHIM"
  unset NG_SHIM
  if [ -z "$BINARY" ] && [ "${NIGHTGAUGE_DEV_REPO_BIN:-}" = "1" ]; then
    for NG_ROOT in "$(git rev-parse --show-toplevel 2>/dev/null)" \
      "$(cd "$(git rev-parse --git-common-dir 2>/dev/null)/.." 2>/dev/null && pwd)"; do
      [ -x "$NG_ROOT/bin/nightgauge" ] || continue
      grep -qx 'module github.com/nightgauge/nightgauge' "$NG_ROOT/go.mod" 2>/dev/null || continue
      NG_ORIGIN="$(git -C "$NG_ROOT" config --get remote.origin.url 2>/dev/null)"
      case "${NG_ORIGIN%.git}" in
        git@github.com:nightgauge/nightgauge | https://github.com/nightgauge/nightgauge | \
          ssh://git@github.com/nightgauge/nightgauge) BINARY="$NG_ROOT/bin/nightgauge"; break ;;
      esac
    done
  fi
  [ -z "$BINARY" ] && [ -x "$HOME/go/bin/nightgauge" ] && BINARY="$HOME/go/bin/nightgauge"
  [ -n "$BINARY" ] && export PATH="$(dirname "$BINARY"):$PATH"

  # --- Record provenance on both entries ---
  # `knowledge stamp` is the ONLY writer of the provenance fields. Never edit
  # frontmatter here with sed, awk or a heredoc: the actor has to be built by
  # the binary from the stage name and the dispatched model, or an entry could
  # claim any provenance it liked and the trust tier recall ranks on would be
  # worthless.
  #
  # --stage does exactly that. It reads NIGHTGAUGE_DISPATCH_MODEL, which the
  # adapters export alongside NIGHTGAUGE_STAGE.
  if [ -n "$BINARY" ]; then
    ISSUE_URL=$("$BINARY" forge issue view "$ISSUE_NUMBER" --json 2>/dev/null | jq -r '.url // empty')

    for KB_ENTRY in "$PRD_FILE" "$DECISIONS_FILE"; do
      [ -f "$KB_ENTRY" ] || continue
      "$BINARY" knowledge stamp "$KB_ENTRY" \
        --stage "${NIGHTGAUGE_STAGE:-feature-planning}" \
        ${ISSUE_URL:+--source "$ISSUE_URL"} \
        >/dev/null 2>&1 \
        || echo "WARNING: could not stamp provenance on $KB_ENTRY" >&2
    done
  else
    echo "WARNING: nightgauge binary unavailable — knowledge provenance not stamped." >&2
  fi

  # --- Enrichment quality validation ---
  # Verify the AI replaced the seeded TODO placeholders with real content. The
  # embedded TRD/QRD markers only exist in unfilled scaffold comments, so their
  # presence means Technical Approach or Quality & NFRs was left empty.
  UNREPLACED_PRD=$(grep -c 'embedded TRD\|embedded QRD\|prevent scope creep' "$PRD_FILE" 2>/dev/null || echo "0")
  UNREPLACED_DEC=$(grep -c '{[A-Z_]\{3,\}}' "$DECISIONS_FILE" 2>/dev/null || echo "0")
  if [ "$UNREPLACED_PRD" -gt 0 ] || [ "$UNREPLACED_DEC" -gt 0 ]; then
    echo "WARNING: Knowledge enrichment left placeholders (PRD seeded-comments: $UNREPLACED_PRD, decisions: $UNREPLACED_DEC)."
    echo "The AI MUST replace the seeded TODO comments in Technical Approach, Quality & Non-Functional Requirements, and Out of Scope with real content."
    echo "Go back and write real content for each placeholder in $PRD_FILE and $DECISIONS_FILE."
  fi

  # Warn if ADR placeholder text was not replaced
  if grep -q '\[Decision Title — replace this placeholder\]\|\[Background and constraints\|replace this placeholder\]' "$DECISIONS_FILE" 2>/dev/null; then
    echo "WARNING: decisions.md still contains placeholder text. Replace all placeholder text in ADR blocks with actual decisions from your planning."
  fi

  # List all .md files in knowledge directory for knowledge_entries
  KNOWLEDGE_ENTRIES=$(ls "$KNOWLEDGE_PATH"/*.md 2>/dev/null | xargs -I{} basename {} | jq -R . | jq -s .)

  # Patch knowledge_path and knowledge_entries into planning context
  PLANNING_FILE="$("${NIGHTGAUGE_BIN:-nightgauge}" layout path pipeline planning-${ISSUE_NUMBER}.json)"
  tmp=$(mktemp)
  jq \
    --arg kp "$KNOWLEDGE_PATH" \
    --argjson ke "${KNOWLEDGE_ENTRIES:-[]}" \
    '.knowledge_path = $kp | .knowledge_entries = $ke' \
    "$PLANNING_FILE" > "$tmp" &&
    "${NIGHTGAUGE_BIN:-nightgauge}" layout write pipeline "planning-${ISSUE_NUMBER}.json" --from "$tmp" >/dev/null
  rm -f "$tmp"

  # Also patch knowledge_path into issue context if it was deferred
  ISSUE_FILE="$("${NIGHTGAUGE_BIN:-nightgauge}" layout path pipeline issue-${ISSUE_NUMBER}.json)"
  if [ -f "$ISSUE_FILE" ]; then
    EXISTING_KP=$(jq -r '.knowledge_path // empty' "$ISSUE_FILE" 2>/dev/null)
    if [ -z "$EXISTING_KP" ]; then
      tmp=$(mktemp)
      jq --arg kp "$KNOWLEDGE_PATH" '.knowledge_path = $kp' "$ISSUE_FILE" > "$tmp" &&
        "${NIGHTGAUGE_BIN:-nightgauge}" layout write pipeline "issue-${ISSUE_NUMBER}.json" --from "$tmp" >/dev/null
      rm -f "$tmp"
    fi
  fi

  echo "planning-${ISSUE_NUMBER}.json updated with knowledge_path and knowledge_entries"

  # --- Tradeoff validation gate ---
  # When knowledge.require_decisions is true, enforce that decisions.md contains
  # at least one ADR block when the plan has 2+ distinct tradeoff keywords.
  # Tradeoff keywords are loaded from configs/knowledge-tradeoff-keywords.yaml.
  # $BINARY was resolved above, before the provenance stamp.
  if [ -n "$BINARY" ]; then
    VALIDATE_OUTPUT=$("$BINARY" knowledge validate "$ISSUE_NUMBER" --workdir "." 2>&1)
    VALIDATE_EXIT=$?
    if [ $VALIDATE_EXIT -ne 0 ]; then
      echo ""
      echo "ERROR: decisions.md validation failed — see details below."
      echo "$VALIDATE_OUTPUT"
      echo ""
      echo "The plan contains tradeoff signals that require documented decisions."
      echo "Add at least one ADR block to $DECISIONS_FILE:"
      echo ""
      echo "  ## ADR-001: [Decision Title]"
      echo "  **Status**: Proposed"
      echo "  **Context**: [Background and constraints]"
      echo "  **Decision**: [What was decided and why]"
      echo "  **Consequences**: [Impact and trade-offs]"
      echo ""
      echo "To disable this gate: set knowledge.require_decisions: false in .nightgauge/config.yaml"
      exit 1
    fi
  fi
else
  echo "No knowledge_path found and knowledge not enabled — skipping knowledge base enrichment."
fi
```

**AI-generated content for enrichment**: The `{APPROACH_SUMMARY}`,
`{IN_SCOPE_SUMMARY}`, `{OUT_OF_SCOPE_SUMMARY}`, `{FILES_TO_CHANGE_LIST}`, and
`{KEY_CONSTRAINTS}` placeholders MUST be replaced by the AI with actual content
derived from planning. The bash block writes the template; the AI determines and
writes the real content. **Do NOT leave `{PLACEHOLDER}` tokens in the final
files** — the enrichment validation above will flag them.

For `decisions.md`, replace the `Example:` row with actual decisions and add
additional rows as needed. The secondary validation above will warn if the
example row is not replaced.

**If no meaningful decisions were made during planning** (e.g., the issue is a
straightforward bugfix), write a single decision entry explaining why no
architectural choices were needed, rather than leaving the decisions file empty.
