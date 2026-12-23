# Nightgauge Scripts

This directory provides discoverable entry points to the Nightgauge
deterministic helpers. Most pipeline-state logic now lives in the compiled
`nightgauge` Go binary (see [../docs/GO_BINARY.md](../docs/GO_BINARY.md));
the scripts kept here are the few shell entry points that are still used
directly.

## Available Scripts

### install-agent-skills.sh

To refresh the committed plugin-skills mirror after editing `skills/`, use
`--generate-only`. It writes only inside this checkout:

```bash
./scripts/install-agent-skills.sh --generate-only
```

Every other install form, including the bare one, **changes global state on this
machine**: it installs the skills into the agent tools from the **local working
tree**, so skills you edit here are usable in any project you open with Claude
Code, Codex, or Grok. These forms refuse to run in a linked worktree, exit 1, and
name the primary checkout to run from, because the marketplace would break when
the worktree is removed and unmerged skills would reach every project.
`--generate-only` and `--check-mirror` still work in a linked worktree.

```bash
# Global installs, from the primary checkout
./scripts/install-agent-skills.sh                # refresh Claude Code + Codex + Grok
./scripts/install-agent-skills.sh --claude-only  # only Claude Code plugins
./scripts/install-agent-skills.sh --codex-only   # only Codex (~/.codex/skills)
./scripts/install-agent-skills.sh --grok-only    # only Grok (~/.grok/skills + plugin)
./scripts/install-agent-skills.sh --adopt        # also replace old copies proven shipped
```

Codex and Grok report `installed N of M, skipped K`. A directory without
`.nightgauge-installed` is never replaced by a plain install, so K above zero leaves
it on its old skills: the other tools still refresh, then the run prints
`Agent skill sync INCOMPLETE` and exits non-zero. An operator's own directory with a
skill's name, such as `update-docs`, keeps every run in that state until it is
renamed or removed.

`--adopt` works with the default run, `--codex-only` and `--grok-only`. It replaces a
marker-less directory only when its `SKILL.md` (for `_shared`, every file) is a blob
in this repository's git history, and moves the old copy to
`<skills root>.nightgauge-adopted/<UTC-stamp>/<name>`. Anything else is left alone
and named. A shallow clone or missing history is refused with exit 1, and nothing is
written. Delete the moved copies when you no longer want them.

An install removes a directory holding the marker when its skill has left `skills/`,
and the Grok path removes `nightgauge` plugin and marketplace entries whose path no
longer exists.

What it does:

- **Claude Code:** points the `nightgauge-plugins` marketplace at this
  local checkout and force-reinstalls its plugins (invoked as
  `/nightgauge:<name>`).
- **Codex:** mirrors every `skills/*` skill into `~/.codex/skills/` (invoked as
  `$nightgauge-<name>`).
- **Grok:** mirrors every `skills/*` skill into `~/.grok/skills/` under the
  canonical names (invoked as `/nightgauge-issue-create`) and best-effort
  installs the Nightgauge plugin via `grok plugin marketplace add` /
  `grok plugin install … --trust`. Canonical copies never receive
  `disable-model-invocation` (that injection is Claude-plugin-only).

Runs automatically as part of the VS Code extension `dev-install.sh` (set
`NIGHTGAUGE_SKIP_SKILL_SYNC=1` to skip). The extension itself bundles the
pipeline skills into the `.vsix` separately.

#### Relative links are re-based on the way into the mirror (#831)

`claude-plugins/nightgauge/skills/<short>/` is two levels deeper than
`skills/<name>/` and drops the `nightgauge-` prefix from the directory name.
A verbatim copy therefore breaks two kinds of relative link at once: a doc
reference written as `../../docs/X.md` lands on `claude-plugins/nightgauge/`,
which has no `docs/`, and a sibling reference such as
`../nightgauge-issue-audit/SKILL.md` names a directory that does not exist under
the mirror. `scripts/lib/mirror_links.py` re-bases both during generation, using
only path arithmetic — so the generator emits identical output whether it writes
the real mirror or the temp directory `--check-mirror` compares against.

An installed copy carries no `docs/` at all, so a target outside the shipped
tree becomes a GitHub URL: `blob/main` in the mirror, and the release tag (or
`main`) in `dist/skills` and in Codex, Grok and OpenCode installs (#2764).
Before that, `scripts/lib/mirror_includes.py` expands each `<!-- include: -->`
directive into the mirror, because Claude Code loads a plugin skill without
expanding it; `scripts/test-mirror-includes.sh` covers it.

Two gates, asking different questions:

| Gate                                     | Question                                  |
| ---------------------------------------- | ----------------------------------------- |
| `install-agent-skills.sh --check-mirror` | Does the mirror equal generator output?   |
| `check-mirror-links.py`                  | Does each mirrored link name a real file? |
| `check-mirror-links.py --root DIR`       | ...inside the tree that actually ships?   |

Only the second can see this class. The drift gate compares the mirror against
the generator's own output, so while the generator copied links verbatim both
sides carried the identical dead links and it was green **by construction** — a
green guard is evidence about the guard's pattern, not about the tree.
`scripts/test-mirror-link-check.sh` pins that the link gate still fails closed.

This is unrelated to the skill-composition **path rewrite** documented in
[../docs/GO_BINARY.md](../docs/GO_BINARY.md#skill-composition-issue-78--adr-016).
That rewrite resolves `skills/_shared/` include directives to absolute paths in
a rendered prompt at run time; it has never looked at markdown doc links, and it
never touches the committed mirror. Nothing regressed there.

### run-stage.sh

Unified stage entry point for non-Claude adapters. Used by `skillRunner.ts` and
available for direct invocation.

```bash
# Usage
./scripts/run-stage.sh <adapter> <stage> <issue-number> [stage-options...]

# Examples
./scripts/run-stage.sh codex issue-pickup 554
./scripts/run-stage.sh gemini feature-dev 554 --model gemini-2.5-pro
```

**Supported Adapters:** the agentic non-Claude adapters wired in
`skillRunner.ts`, such as `codex`, `gemini`, `copilot` and `opencode`.
Chat-only adapters (`gemini-sdk`, `openai-compatible`) are refused.

**Supported Stages:**

- `issue-pickup`
- `feature-planning`
- `feature-dev`
- `feature-validate`
- `pr-create`
- `pr-merge`

**Runtime Requirements:**

- `node`, `git`, and `gh` installed
- Adapter-specific CLI tool installed (`codex` or `gemini`)
- `packages/nightgauge-sdk/dist/cli/index.js` exists
  (`npm run -w @nightgauge/sdk build`)
- `gh auth` is configured

## Plugin install docs gate

The Claude plugin install docs have their own gate.
`check-plugin-install-docs.sh` requires a binary step and `nightgauge doctor`, bans
settings-based routes, and runs the documented commands in a scratch
`CLAUDE_CONFIG_DIR` against a temporary mirror of `HEAD`.
`test-check-plugin-install-docs.sh` proves each arm can go red. The same script
runs `claude plugin validate --strict` on the plugin and the marketplace.
Getting the pinned Claude Code is limited to 180 seconds per step; on a slow link,
raise `PLUGIN_PROVISION_TIMEOUT_SECS`. A timeout exits 2 with `HARNESS ERROR`.

## Project Board And Pipeline State

Project board sync, config generation, config validation, and context cleanup
are handled by the `nightgauge` Go binary rather than standalone shell
scripts:

| Task                       | Command                                  |
| -------------------------- | ---------------------------------------- |
| Move board status          | `nightgauge project sync-status <n> <s>` |
| Add issue to project board | `nightgauge project add <n>`             |
| Epic completion check      | `nightgauge epic check-completion <n>`   |
| Environment health check   | `nightgauge doctor`                      |

See [../docs/GO_BINARY.md](../docs/GO_BINARY.md) for the full CLI reference.

## Configuration

Configuration is read from `.nightgauge/config.yaml`:

```yaml
project:
  number: 10 # GitHub Project number (from URL: /orgs/owner/projects/10)
```

## Environment Variables

| Variable                     | Description                         |
| ---------------------------- | ----------------------------------- |
| `NIGHTGAUGE_PROJECT_NUMBER`  | Override project number from config |
| `NIGHTGAUGE_SKIP_PROJECT`    | Skip project board sync entirely    |
| `NIGHTGAUGE_HOOKS_DEBUG`     | Enable debug logging for hooks      |
| `NIGHTGAUGE_SKIP_SKILL_SYNC` | Skip skill sync during dev-install  |

## Author

nightgauge
