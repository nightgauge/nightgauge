# Knowledge Base Read and Recall Prior Decisions (Phases 3.5, 3.7)

This reference carries the procedural detail for reading the scaffolded
knowledge base (Phase 3.5) and recalling semantically-related prior decisions
(Phase 3.7). Follow the section matching the phase you are currently in.

## Contents

- [Phase 3.5: Knowledge Base Read](#phase-35-knowledge-base-read)
- [Phase 3.5.1: Cross-Repo and Workspace Knowledge Detection](#phase-351-cross-repo-and-workspace-knowledge-detection)
- [Phase 3.7: Recall Prior Decisions](#phase-37-recall-prior-decisions)

## Phase 3.5: Knowledge Base Read

**PURPOSE**: When `knowledge_path` is set in the issue context, read the
scaffolded `PRD.md` to pre-load issue-derived requirements before producing the
plan. This avoids re-deriving content that issue-pickup already extracted and
ensures the plan builds on it rather than replacing it.

`knowledge_path` is absolute, and the issue context decides it: the run
worktree's knowledge base in a repository that commits its knowledge base, the
main checkout's otherwise (#2194, #4276; see
[docs/KNOWLEDGE_BASE.md](https://github.com/nightgauge/nightgauge/blob/main/docs/KNOWLEDGE_BASE.md)). Read it as given,
never relative to the cwd.

**A retry can find an earlier attempt's drafts here.** In the main checkout they
outlive the run. In a repository that commits its knowledge base they can come
with a reused run worktree or with the issue's branch. A `PRD.md` filled past
its scaffold, or `Proposed` ADRs in `decisions.md`, with `status: draft`, may be
a failed or unmerged earlier run's work. Treat them as a hypothesis: reuse what
the code and the issue confirm, and where your plan differs, the plan wins and
Phase 5.5 updates the drafts to match it. Do not rework a sound plan to fit
them.

**No-op when `knowledge_path` is null or unset** — silently skip to Phase 4.

```bash
ISSUE_NUMBER="${NIGHTGAUGE_ISSUE_NUMBER:-$(git branch --show-current | sed -n 's#^[^/]*/\([0-9]*\)-.*#\1#p')}"
: "${ISSUE_NUMBER:?set NIGHTGAUGE_ISSUE_NUMBER or check out the issue branch}"
KNOWLEDGE_PATH=$(jq -r '.knowledge_path // empty' "$("${NIGHTGAUGE_BIN:-nightgauge}" layout path pipeline issue-${ISSUE_NUMBER}.json)" 2>/dev/null)

if [ -n "$KNOWLEDGE_PATH" ] && [ -d "$KNOWLEDGE_PATH" ]; then
  PRD_FILE="${KNOWLEDGE_PATH}/PRD.md"

  if [ -f "$PRD_FILE" ]; then
    echo "=== Reading scaffolded PRD.md from knowledge directory ==="
    cat "$PRD_FILE"
    echo ""
    echo "Use the above PRD content as initial context for planning."
    echo "The plan should build on these requirements, not duplicate them."
  fi
else
  echo "No knowledge_path found — skipping knowledge base read."
fi
```

### Phase 3.5.1: Cross-Repo and Workspace Knowledge Detection

Calls the Go binary to enumerate both cross-repo and workspace-level knowledge
directories in a single deterministic pass. No Python required.
`--skip-if-tracked` keeps the listing from rewriting `index.md` in a repository
that commits its knowledge base, which would leave a checkout dirty (#4401).

```bash
KNOWLEDGE_JSON=$("${NIGHTGAUGE_BIN:-nightgauge}" knowledge index --skip-if-tracked --cross-repo --workspace --limit 20 --json 2>/dev/null || echo '{}')
CROSS_REPO_ENTRIES_JSON=$(printf '%s\n' "$KNOWLEDGE_JSON" | jq -c '.cross_repo_knowledge // []')
WORKSPACE_KB_ENTRIES_JSON=$(printf '%s\n' "$KNOWLEDGE_JSON" | jq -c '.workspace_kb // []')

REPO_COUNT=$(printf '%s\n' "$CROSS_REPO_ENTRIES_JSON" | jq 'length' 2>/dev/null || echo "0")
if [ "$REPO_COUNT" -gt 0 ]; then
  echo "=== Cross-Repo Knowledge Found: $REPO_COUNT sibling repo(s) ==="
  printf '%s\n' "$CROSS_REPO_ENTRIES_JSON" | jq -r '.[] | "  - \(.repo): \(.entries | length) entries at \(.path)"'
  echo ""
  echo "Read decisions.md and PRD.md from related sibling issues for planning context."
  echo "Focus on entries related to the current issue (same epic parent or referenced issue numbers)."
  echo "Limit reading to avoid token waste — prefer decisions.md over full PRD body."
fi

WS_KB_COUNT=$(printf '%s\n' "$WORKSPACE_KB_ENTRIES_JSON" | jq 'length' 2>/dev/null || echo "0")
if [ "$WS_KB_COUNT" -gt 0 ]; then
  echo "=== Workspace KB entries: $WS_KB_COUNT namespace(s) ==="
  printf '%s\n' "$WORKSPACE_KB_ENTRIES_JSON" | jq -r '.[] | "  - [[\(.namespace):...]]: \(.entries | length) entries at \(.path)"'
  echo ""
  echo "When planning touches cross-repo contracts, product principles, or"
  echo "ecosystem architecture, read matching entries above via the wiki-link"
  echo "namespaces: [[product:x]], [[cross-repo:x]], [[architecture:x]]."
fi
```

## Phase 3.7: Recall Prior Decisions

**PURPOSE**: Query the knowledge base for decisions from prior issues that are
semantically related to the current issue. Inject the top-N results as a
"Prior Decisions" section into the planning context before the plan is generated,
so the planning agent respects accumulated architectural decisions instead of
re-deriving them.

**No-op conditions** (skip silently, set `RECALL_HITS="[]"`):

- `knowledge.enabled: false` in `.nightgauge/config.yaml` (absent means enabled — ADR-020)
- No knowledge index exists (`.nightgauge/knowledge/` is empty or missing)
- `nightgauge knowledge recall` exits with an error
- Recall returns 0 results above threshold

**Query construction**: Concatenate issue title + space + first 1500 chars of
issue body + space + acceptance criteria bullets (one per line), then truncate
to 4096 characters total.

```bash
ISSUE_NUMBER="${NIGHTGAUGE_ISSUE_NUMBER:-$(git branch --show-current | sed -n 's#^[^/]*/\([0-9]*\)-.*#\1#p')}"
: "${ISSUE_NUMBER:?set NIGHTGAUGE_ISSUE_NUMBER or check out the issue branch}"
# Step 3.7.1: Check knowledge.enabled guard
# Absent means ON (ADR-020) — only an explicit `false` opts out.
KB_ENABLED=$(jq -r '.knowledge.enabled // true' .nightgauge/config.yaml 2>/dev/null || echo "true")
RECALL_HITS="[]"
RECALL_HIT_COUNT=0
RECALL_QUERY_ID=""

if [ "$KB_ENABLED" != "true" ]; then
  echo "Phase 3.7: knowledge.enabled=false — skipping recall"
else
  # Step 3.7.2: Build query string from issue title + body excerpt + ACs
  ISSUE_TITLE=$(jq -r '.title // ""' "$("${NIGHTGAUGE_BIN:-nightgauge}" layout path pipeline issue-${ISSUE_NUMBER}.json)" 2>/dev/null || echo "")
  ISSUE_BODY=$(jq -r '.body // ""' "$("${NIGHTGAUGE_BIN:-nightgauge}" layout path pipeline issue-${ISSUE_NUMBER}.json)" 2>/dev/null | head -c 1500 || echo "")
  ISSUE_ACS=$(jq -r '.requirements.acceptance_criteria[]? // empty' "$("${NIGHTGAUGE_BIN:-nightgauge}" layout path pipeline issue-${ISSUE_NUMBER}.json)" 2>/dev/null | head -20 | tr '\n' ' ' || echo "")

  RECALL_QUERY="${ISSUE_TITLE} ${ISSUE_BODY} ${ISSUE_ACS}"
  # Truncate to 4096 chars
  RECALL_QUERY="${RECALL_QUERY:0:4096}"

  # Step 3.7.3: Read config params
  RECALL_LIMIT=$(jq -r '.knowledge.recall.planning_limit // 5' .nightgauge/config.yaml 2>/dev/null || echo 5)
  RECALL_THRESHOLD=$(jq -r '.knowledge.recall.planning_threshold // 0' .nightgauge/config.yaml 2>/dev/null || echo 0)

  # Step 3.7.4: Invoke recall
  RECALL_RESULT=$("${NIGHTGAUGE_BIN:-nightgauge}" knowledge recall "$RECALL_QUERY" \
    --json \
    --limit "$RECALL_LIMIT" \
    --locations "local,cross-repo,workspace" \
    2>/dev/null || echo '{"hits":[],"total_hits":0,"query_id":""}')

  RECALL_HITS=$(printf '%s\n' "$RECALL_RESULT" | jq -c '.hits // []')
  RECALL_QUERY_ID=$(printf '%s\n' "$RECALL_RESULT" | jq -r '.query_id // ""')

  # Step 3.7.5: Filter by threshold (skip filter when threshold is 0)
  THRESH_NONZERO=$(awk "BEGIN{print ($RECALL_THRESHOLD > 0) ? 1 : 0}" 2>/dev/null || echo 0)
  if [ "$THRESH_NONZERO" = "1" ]; then
    RECALL_HITS=$(printf '%s\n' "$RECALL_HITS" | jq --argjson thresh "$RECALL_THRESHOLD" \
      '[.[] | select(.score >= $thresh)]')
  fi

  RECALL_HIT_COUNT=$(printf '%s\n' "$RECALL_HITS" | jq 'length')

  if [ "$RECALL_HIT_COUNT" -gt 0 ]; then
    echo "Phase 3.7: Recall found $RECALL_HIT_COUNT prior decisions above threshold"

    # Step 3.7.6: Emit telemetry (fire-and-forget)
    "${NIGHTGAUGE_BIN:-nightgauge}" knowledge telemetry record \
      --type recall \
      --recall-id "$RECALL_QUERY_ID" \
      --result-count "$RECALL_HIT_COUNT" \
      --stage feature-planning \
      2>/dev/null || true

    printf '%s\n' "$RECALL_HITS" | jq -c '.[]' | while IFS= read -r hit; do
      HIT_RANK=$(printf '%s\n' "$hit" | jq -r '.rank')
      HIT_PATH=$(printf '%s\n' "$hit" | jq -r '.path')
      "${NIGHTGAUGE_BIN:-nightgauge}" knowledge telemetry record \
        --type recall_hit \
        --path "$HIT_PATH" \
        --recall-id "$RECALL_QUERY_ID" \
        --hit-index "$HIT_RANK" \
        --stage feature-planning \
        2>/dev/null || true
    done

    # Step 3.7.7: Read full content of top-ranked decision files
    echo "=== Prior Decisions (full content) ==="
    printf '%s\n' "$RECALL_HITS" | jq -r '.[].path' | while IFS= read -r hit_path; do
      if [ -f "$hit_path" ]; then
        echo "--- $hit_path ---"
        cat "$hit_path"
        echo ""
      fi
    done
    echo "=== End Prior Decisions ==="
  else
    echo "Phase 3.7: No prior decisions above threshold — continuing without recall context"
    RECALL_HITS="[]"
  fi
fi
```

**Reading a recall hit.** Every hit carries lifecycle metadata alongside its
score:

| Field                  | Meaning                                                               |
| ---------------------- | --------------------------------------------------------------------- |
| `trust_tier`           | `human-reviewed`, `machine-confirmed`, or `unverified`                |
| `status`               | `draft`, `stable`, or `deprecated`                                    |
| `stale`                | `true` when the entry's `stale_after` has passed                      |
| `lifecycle_multiplier` | The factor already applied to `score`, so the ranking explains itself |

Treat them as follows, and say so in the plan when a hit's tier changes how you
weigh it:

- **`stale: true` or `status: deprecated` is context about the past, not
  guidance.** It records what was decided and why it changed. Cite it when
  explaining a reversal; never carry it forward as a current constraint.
- **`unverified` is a model's unreviewed draft.** Nothing has confirmed it —
  not a merge, not a person. Treat it as a hypothesis worth checking against
  the code, not as an established decision.
- **`human-reviewed` outranks `machine-confirmed` outranks `unverified`** at
  equal relevance, and the ranking already reflects that.

**`.score` is the lifecycle-weighted score**, not raw BM25 — the threshold
below is compared against the weighted number, so a deprecated entry can fall
under a threshold a relevance-equal current entry clears. That is the intent.

**RECALL_HITS** is now set for use in:

- Phase 4 (Produce Plan): include "## Prior Decisions" section when non-empty
- Phase 5 (Write Planning Context): populate `recalled_decisions` field in JSON
