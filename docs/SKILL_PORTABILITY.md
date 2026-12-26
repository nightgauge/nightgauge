# Skill Portability (Cross-Adapter)

Pipeline skills are portable Markdown specs that must run **without modification**
under every execution adapter — Claude (headless + SDK), Codex, Gemini, Grok,
Copilot, OpenCode, Cursor. This document is the contract that keeps them portable
and the guard that enforces it. Introduced by #4029.

> TL;DR for skill authors: never hardcode a `~/.vscode/extensions/...` path,
> resolve the binary via the shared PREFLIGHT cascade, and treat
> `model:` frontmatter, phase markers, and Claude-only tool directives as
> advisory/no-op under non-Claude adapters. The
> `nightgauge preflight skill-portability` gate fails CI on mechanically
> detectable violations: VSCode-extension paths, Claude-only completion hooks,
> and incomplete binary-discovery cascades.

### Audited core skills (#4029)

The six headless pipeline-stage skills are the AC-critical surface and were all
audited and modified to remove their `~/.vscode/extensions` binary-discovery
fallback: `issue-pickup`, `feature-planning`, `feature-dev`, `feature-validate`,
`pr-create`, `pr-merge`. The portability gate then scans **all** skills (and
their `_includes/`/`_shared/`) so the rest stay clean too. See
[SKILL_EVALUATION.md](SKILL_EVALUATION.md) for the eval scenarios covering these
six.

## 1. Binary discovery — provider-neutral, host-provisioned

The `nightgauge` Go binary is not guaranteed to be on `PATH` when a skill
runs. Historically skills globbed
`~/.vscode/extensions/nightgauge.<version>/dist/bin/nightgauge` to find
the extension-bundled copy. That path only exists under VSCode-hosted Claude — it
silently fails under Codex/Gemini/etc., and it even missed the published,
platform-suffixed binary (`nightgauge-<platform>-<arch>`).

### The host exports the binary

The host that spawns a skill now resolves the binary authoritatively and exports
it, so discovery is identical under every adapter:

| Host             | Where                                                                    | What it sets                                  |
| ---------------- | ------------------------------------------------------------------------ | --------------------------------------------- |
| VSCode extension | `skillRunner.runStageSkillHeadless` (via `BinaryResolver.resolveSync()`) | `NIGHTGAUGE_BIN` + prepends its dir to `PATH` |
| Go auto/CLI mode | `internal/execution/manager.go` (via `os.Executable()`)                  | `NIGHTGAUGE_BIN`                              |

An OpenCode stage the Go manager dispatches gets a verified per-stage copy of
that binary instead, at `<run root>/bin/nightgauge`
([ADR-022, amendment 2026-11-27](decisions/022-opencode-multi-provider-adapter.md)).

### The skill cascade (PREFLIGHT)

`skills/_shared/PREFLIGHT.md` resolves `$BINARY` in this **provider-neutral**
order, then prepends `dirname($BINARY)` to `PATH`. That export reaches only the
rest of its own block: an agent runs each fenced block in a fresh shell. Every
later block calls the binary as `"${NIGHTGAUGE_BIN:-nightgauge}" <verb>`, never a
bare `nightgauge <verb>` (#2933):

1. `$NIGHTGAUGE_BIN` (host-exported — primary under any adapter)
2. `command -v nightgauge` (PATH)
3. `$HOME/.nightgauge/bin/nightgauge`, the per-user shim the extension writes;
   on Darwin its symlink target must verify against the Nightgauge Developer ID
   requirement (#2928, the same check as guard.sh step 3a; guard.sh tries it
   after the repo bins)
4. `$REPO_ROOT/bin/nightgauge`, development only
5. canonical-repo `bin/nightgauge` (git worktrees), development only
6. `$HOME/go/bin/nightgauge`

The portability gate checks that every cascade carries these rungs in this
order. Steps 4 and 5 run only with `NIGHTGAUGE_DEV_REPO_BIN=1` in a verified Nightgauge
core checkout, so a foreign repository can never supply the binary (#2758).

No VSCode-extension path appears anywhere in `skills/`.

### guard.sh shares the rungs

`claude-plugins/nightgauge/hooks/lib/guard.sh` is a **Claude-Code-only**
hook (not a skill). It carries the same rungs as PREFLIGHT.md (#3262); its
`~/.vscode/extensions/...` fallback was retired in #2929, since the signed
per-user shim serves the standalone-terminal case. The one difference is
order: guard.sh tries the development-only repo bins before the shim.
guard.sh is **not** scanned by the portability gate.

## 2. Model-tier frontmatter is advisory; the resolved model is not

`model: haiku|sonnet|opus` in a SKILL.md is a **Claude tier name** and is
**advisory only** for pipeline execution — it is never read by the Go or
TypeScript execution layers. Authoritative per-stage model selection lives in
the routing layer (#4021), resolved in this priority order and then mapped to a
concrete per-adapter model:

```
env NIGHTGAUGE_PIPELINE_STAGE_MODEL_<STAGE>
  → config pipeline.stage_models.<stage>
  → DEFAULT_STAGE_MODELS (stageResolver.ts)
  → AutoModelSelector
  → provider-aware registry lookup (resolveModelForAdapter, #56)
```

Tier names are the **canonical** vocabulary; each adapter resolves them at spawn
time (e.g. Codex `sonnet → gpt-5.4`). The resolution chain lives in
`packages/nightgauge/src/utils/resolvers/stageResolver.ts`
(`getStageModel` / `DEFAULT_STAGE_MODELS`); tier→model translation for every
adapter resolves through the provider-aware model registry
(`packages/nightgauge-sdk/src/eval/model-registry.json`, consumed via
`resolveModelForAdapter` — #56). See also [CONFIGURATION.md](CONFIGURATION.md).

Because the field is non-normative, a frontmatter tier may legitimately differ
from the effective default. Concrete example: `feature-planning/SKILL.md`
declares `model: haiku`, but `DEFAULT_STAGE_MODELS` resolves it to `sonnet`
(core-reasoning stage). The resolved value wins; the frontmatter is documentation
only. This divergence is intentional, not drift — frontmatter is deliberately
left untouched here so **Claude invocation is unchanged** (a native
`/nightgauge:*` slash-command invocation may still read it).

### The resolved model is behaviorally significant (ADR 016)

The `model:` field stays advisory. What changed with model-aware skill overlays
is the other end of the chain: the **resolved** model now selects overlay
fragments at render time, so skill rendering is no longer model-independent.
`nightgauge skill render --stage <stage> --model <id>` composes the base
`SKILL.md` with any matching fragments from `_shared/_overlays/` and
`<skill>/_overlays/`. See [MODEL_ADAPTATION.md](MODEL_ADAPTATION.md).

**The portability contract still holds, and holds by construction:**

- Overlays are **additive**. They add a `## Model Adaptation` section; they
  never rewrite the procedure. A base skill and its overlay-composed form
  describe the same stage.
- Resolution is **host-side**, in the Go binary. No adapter has to implement
  anything, and no skill file contains adapter-conditional syntax.
- **Base-only is the fallback, and it is a correct rendering.** An unknown
  model, a tier name that resolves to no descriptor, a provider with no registry
  entries by design (a local model on an OpenCode endpoint), an unreadable fragment, or no `--model`
  at all: every one of these renders the base document and exits 0. That is
  byte-for-byte the behavior that predates overlays.
- **A missing include is not base-only.** An overlay is an optional refinement,
  so its absence is normal. An `<!-- include: -->` target or a phase-include
  target is part of the procedure, so `nightgauge skill render` fails, naming the
  file. A dropped overlay cannot be seen at render time for the same reason its
  absence is normal, so `nightgauge preflight skill-bundle --source-root` catches
  it by comparing the built tree with its source at package time.

**Acknowledged gap.** Adaptation is applied by the render path only. A skill
read _directly_ — opened by hand, or loaded by the harness when a user types
`/nightgauge:<name>`, which since the slash-command/skill unification loads
`claude-plugins/nightgauge/skills/<name>/SKILL.md` with no wrapper to interpose
— sees the base document with no adaptation. `_overlays/` directories are
mirrored into the plugin tree by `scripts/install-agent-skills.sh` but are never
resolved there. This is tolerable exactly because base-only is correct: the
skill is unadapted, never wrong. It is closed for one class of caller —
anything rendering through `nightgauge skill render`, which is every path the
pipeline dispatches. The Go scheduler renders each stage itself. The VS Code
extension renders each headless stage and pipes the render to the Claude CLI;
every other adapter runs as `nightgauge-sdk stage`, and the extension hands it the
same render (or the platform-injected skill) in the file
`NIGHTGAUGE_STAGE_SKILL_RENDER` names, which the SDK prompts with and takes the
tools from instead of the base SKILL.md (#2381). Only `nightgauge-sdk stage` run by
hand, with no such file, prompts from the base document.

## 3. Phase markers are no-op-safe

Skills emit phase markers as HTML comments
(`<!-- phase:start name="…" index=N total=T stage="…" -->`). They are adapter-
neutral: under Codex they pass through the `--json` summarizer as plain text and
are parsed identically to Claude output by the extension's `streamOutputHandler`.
Emitting them under any adapter is harmless — they are never interpreted as code.
No adapter guard is needed. See `packages/nightgauge-sdk/src/events/phaseRegistry.ts`.

## 4. Claude-only directives: what degrades, what does not

**Audit status (#4029, widened by #55 / spike #33 D1):** the six core skills
carry MORE Claude-Code-specific directives than the original audit recorded —
the full set is below, each with its off-Claude behavior. The portability gate
asserts three things mechanically (no VSCode-extension paths; no `hooks:`
frontmatter; every fenced bash resolver block carries every PREFLIGHT rung, in order
— see §5); everything else is documented degradation, so a future
skill adding a genuinely Claude-only, non-degrading directive still needs
authoring care.

**Degrade safely** (present in shipped skills; harmless off-Claude):

- **`AskUserQuestion`** — stripped from the tool list in headless mode
  (`FilterHeadlessTools` in `internal/skillrender/render.go`, `filterHeadlessTools`
  in the SDK); headless stages fail fast on an undecidable instead. A skill whose
  only tool is `AskUserQuestion` is refused headless, naming its file (#2390).
- **`agent:` / `context: fork`** — frontmatter directives consumed only by the
  Claude-Code SDK forking layer; never parsed by the Go/SDK pipeline executors,
  so under Codex/Gemini the skill simply runs inline.
- **`Task`, `Bash`, etc.** — mapped to a Codex sandbox/approval mode by #4026
  (`internal/execution/adapters/codex_sandbox.go`). Unknown tools fall through
  to the most restrictive (read-only) mode — conservative, never a privilege
  escalation.
- **Body-level `Task` fan-out instructions** ("launch a subagent to …") — inert
  prose on hosts without subagents. Every fan-out in the core skills must carry
  an inline fallback (run the work in the main context) — feature-planning's
  pattern mining and doc gathering both do (#55). A failure-only fallback is
  NOT enough; the no-capability path must be explicit.
- **`disable-model-invocation`** — consumed by Claude Code's skill loader to
  bar free-form LLM reasoning calls; other hosts never grant those calls in
  the first place, so absence of enforcement changes nothing.
- **`orchestration:` frontmatter** — consumed by the SDK workflow engine,
  which drives non-Claude adapters through the portable `SdkFanoutRunner`
  floor; on hosts with no workflow engine at all, the block is ignored and the
  skill body's inline fallbacks apply.
- **`programmatic-tools:` (PTC)** — a Claude-Code capability grant; other
  hosts ignore the key. Skills must not DEPEND on PTC results — treat them as
  an acceleration, with the deterministic `nightgauge` verbs as the floor.

**Do NOT degrade — banned or requiring explicit design:**

- **`hooks:` (Stop-hook completion gates)** — silently never fire off-Claude,
  which is a correctness hole, not a degradation (spike #33 finding D2). The
  feature-dev / feature-validate completion checks moved into Go StageGates
  (`internal/orchestrator/gates`, #55), and the portability gate now REJECTS
  any `hooks:` key in skill frontmatter.
- **MCP tools (`mcp__*`) / `Skill()` chaining** — available only where the
  host provisions MCP servers / skill invocation. A stage step that _gates
  correctness_ on these must ship a non-MCP fallback in the same skill body
  (see feature-validate's UI gates, which degrade to a logged skip — the skip
  is visible in gate metrics, never silent).

### OpenCode host (Experimental)

How the `opencode` adapter
([ADR-022](decisions/022-opencode-multi-provider-adapter.md)) hosts a skill:

- **Skill delivery.** For pipeline runs the stage's skills are rendered into
  the prompt (`nightgauge skill render`); OpenCode's own Claude-skill and
  Claude-prompt discovery is switched off, so the operator's `~/.claude`
  skills never load.
- **`_includes` and `_shared` access.** A rendered skill's read directives
  are absolute paths into the skills tree the render resolved
  (`$NIGHTGAUGE_SKILLS_ROOT`, the bundle's `skills/` beside the binary or
  `<prefix>/skills`,
  `<workspace>/skills`, or the Claude Code plugin's marketplace clone under
  `~/.claude/plugins/marketplaces/nightgauge-plugins/skills`, in the order
  `nightgauge skill roots` reports for every host), which can lie outside the worktree. The per-run
  `external_directory` allow-list grants that whole tree read-only (both its
  given and symlink-resolved path forms), with a matching `edit` deny, so
  `_includes/…` and `skills/_shared/…` resolve for the core repository and
  for a consumer repository whose skills live only in the bundle (#2191).
  The tree is allow-listed in place rather than copied into the worktree: a
  copy would land in the consumer's working tree as untracked files a stage
  could commit, and would drift from the binary that rendered the prompt.
  "Read-only" holds for the file tools only: a stage granted Bash can still
  change files there, because `external_directory` also admits a shell
  command's path arguments (ADR-022, amendment 2026-09-30).
- **Knowledge base access.** Every run has one knowledge base: the main
  checkout's `.nightgauge/knowledge`, resolved from the worktree through
  `git rev-parse --git-common-dir` (#2194), or the worktree's own when the
  worktree tracks its knowledge base (#4276). Stages receive it as
  `NIGHTGAUGE_KNOWLEDGE_DIR`; OpenCode's `external_directory` allow-list
  grants it read and write (the only external root without an `edit` deny),
  and the Claude adapters pass it as `--add-dir`.
- **Skills tree access on Claude.** Stage spawns pass the resolved skills tree
  as `--add-dir`, so a rendered skill's includes read without user-level
  `additionalDirectories`, and pair it with a `--disallowedTools` `Edit(path)` rule
  for every form of that tree: as given, symlink-resolved, and on a system alias such
  as `/tmp` (#2718). `Edit` is the rule that works: it stops `Write` too, while the CLI
  does not match a `Write(path)` rule against file permissions. `TestClaudeSkillsTreeLive`
  proves the read and the deny against the installed CLI. As with OpenCode, read-only
  holds for the file tools only. A tree inside the stage's worktree gets
  neither flag: it is already reachable, and it is the checkout the stage may need to change.
- **Hooks map to the Nightgauge OpenCode plugin.** Claude `PreToolUse` gates
  run as the plugin's `execute.before` handler, registered through
  `ctx.tool.hook` on OpenCode 2.x; completion checks are Go StageGates, as for
  every non-Claude host. A tool the plugin cannot map is blocked closed.
- **Headless permissions.** A permission that resolves to `ask` is
  auto-rejected and the process still exits 0 (opencode 1.18.30), so
  Nightgauge's permission maps contain only `allow` and `deny`, and a
  rejected-permission tool event is classified as a failure.
- **Frontmatter that degrades.** `model:` is advisory (the dispatched
  `<provider>/<model>` wins), `agent:` / `context: fork` run inline, and
  body-level `Task` fan-out falls back inline because subagents are denied
  under the current plugin gate.

## 5. Validation

| Tier                    | What                                                                                                                                                   | Where                                                                                               | CI?                                                |
| ----------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------ | --------------------------------------------------------------------------------------------------- | -------------------------------------------------- |
| Deterministic gate      | No `.vscode/extensions` paths; no `hooks:` frontmatter; every fenced bash resolver block contains every PREFLIGHT cascade rung, in order (#365, #2928) | `nightgauge preflight skill-portability` (Go) + `scripts/lint-skills/portability.sh` (shell mirror) | ✅ `.github/workflows/lint.yml`                    |
| Live cross-adapter eval | Behavioral parity of the 6 core skills across adapters                                                                                                 | `docs/SKILL_EVALUATION.md` (live mode)                                                              | ❌ requires adapter binaries + auth — run manually |

The deterministic gate is the regression guard: it fails the moment any skill
reintroduces a VSCode-extension path, a Claude-only `hooks:` completion gate,
a fenced resolver block that drifted from PREFLIGHT.md, or a bare
`nightgauge <verb>` at command position in a bash block
(`bare_binary_invocation`, #2933), or a bash block that reads `$BINARY`
without assigning it (`unset_binary_read`, #3334). Cascade checks are
block-scoped: a complete block elsewhere in the same file cannot hide a
truncated sibling. The live multi-adapter eval (running the
skills against real Codex/Gemini binaries) cannot run in CI because it needs
authenticated adapter binaries — it is documented as a manual/opt-in step in
[SKILL_EVALUATION.md](SKILL_EVALUATION.md).

**On the #4029 acceptance criteria.** "Discovery works under Codex" and
"validated by a cross-adapter skill eval" are satisfied by the CI-enforceable
deterministic gate plus the host-provisioning of `$NIGHTGAUGE_BIN` (which is
adapter-agnostic by construction — see §1). Empirical end-to-end execution
against live Codex/Gemini binaries is the manual eval tier above: it is the
behavioral complement to the structural gate, deliberately not gated in CI
because it requires authenticated third-party CLIs. The structural gate is what
holds the line on every PR.

## Related

- `skills/_shared/PREFLIGHT.md` — the canonical discovery cascade
- `claude-plugins/nightgauge/hooks/lib/guard.sh` — Claude-only sibling
- [CONFIGURATION.md](CONFIGURATION.md) — model resolution
- [DOCTOR.md](DOCTOR.md) — doctor findings, incl. per-adapter readiness and binary discovery
- #4026 (allowed-tools → Codex sandbox), #4021 (model routing), #3262 (cascade sync)
