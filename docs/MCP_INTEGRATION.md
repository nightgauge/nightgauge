# MCP Server Integration Guide

This guide explains how to configure MCP (Model Context Protocol) servers for
use with Nightgauge pipeline agents. With MCP, you can extend each pipeline
stage with additional tools — file system access, database queries, browser
automation, and more — without modifying Nightgauge itself.

> **See also:** [Configuration Reference](CONFIGURATION.md) for the full
> `.nightgauge/config.yaml` schema.

---

## Overview

MCP servers expose tools that AI agents can call during a pipeline stage.
Pipeline stages run as CLI subprocesses of whichever provider the stage is
configured to use (Claude, Codex, Gemini, Copilot, Grok, OpenCode, …). A Claude
or OpenCode stage starts with the repository's servers and no others. With any
other provider, the servers in that CLI's own configuration start too.

You declare MCP servers **once**, in the repository: `.mcp.json` at its root,
and/or `mcpServers` in `.claude/settings.json`. The pipeline hands those servers
to Claude, Codex and OpenCode stages itself (see
[Per-Provider MCP Configuration](#per-provider-mcp-configuration-claude--codex)).
You do not maintain a second, provider-specific server list.

The `allowed-tools` frontmatter field in each SKILL.md controls which tools that
stage's agent may invoke. Adding an MCP server tool name to `allowed-tools`
grants that stage permission to use it. A `Tool(pattern)` entry such as
`Bash(gh *)` is one entry; [CODE_STANDARDS.md](CODE_STANDARDS.md#required-fields-in-order)
gives the field's grammar. The Go binary and the SDK read the field the same way,
and a non-interactive stage is granted every entry but `AskUserQuestion`.

### How It Fits Together

```
.mcp.json                      ← The repository's MCP servers
       │
       ▼
Claude CLI subprocess           ← Each pipeline stage agent, started with them
       │
       ▼
SKILL.md allowed-tools: [...]   ← Per-stage tool permission list
       │
       ▼
MCP tool calls during stage     ← e.g., mcp__filesystem__read_file
```

---

## Per-Provider MCP Configuration (Claude + Codex)

Different CLI providers read MCP configuration from different places. You author
the config once (Claude-native), and the pipeline bridges it to each provider.

| Provider              | Reads MCP servers from                                                       | How it gets there                                                               |
| --------------------- | ---------------------------------------------------------------------------- | ------------------------------------------------------------------------------- |
| Claude (`claude`)     | A per-run file                                                               | **Written per run** by the pipeline from the repository's servers.              |
| Codex (`codex`)       | `$CODEX_HOME/config.toml` (default `~/.codex/config.toml`) `[mcp_servers.*]` | **Provisioned automatically** by the pipeline before every Codex stage (#4025). |
| OpenCode (`opencode`) | The per-run config's `mcp` block                                             | **Written per run** by the pipeline from the repository's servers (#1626).      |

### How a Claude stage gets its servers

When a stage starts, the pipeline reads `.mcp.json` and `.claude/settings.json`
in the stage's checkout (`.mcp.json` wins on a name clash), writes their servers
to a private file outside it, and removes the file when the stage ends. Claude
Code starts those servers and no others:

- **Your own servers do not start.** That covers the ones in your user-level
  Claude Code configuration, in plugins, in your claude.ai account and in an
  organization's `managedMcpServers`. If a stage needs one, declare it in the
  repository's `.mcp.json`.
- **A server that cannot start is named in the stage's log**, with the reason.
  The usual one is an entry with a `url` and no `type`, which Claude Code
  rejects: add `"type": "http"`.
- **`disabledMcpjsonServers` still works**, in the repository's settings files,
  in yours and in your organization's. If one that your organization installed
  cannot be read, no server starts and the stage's log names the file. Claude
  Code itself applies `allowedMcpServers` and `deniedMcpServers`.
- **An organization's `managed-mcp.json` decides alone.** Where one is
  installed, Claude Code starts its servers and the pipeline adds none.

A reviewer (`nightgauge review`) starts with no MCP server.

### How Codex provisioning works

Codex does **not** read `.mcp.json` or `.claude/settings.json`. It reads
`[mcp_servers.<name>]` tables from its global config. Before a Codex stage
spawns, the pipeline reads the same servers a Claude stage would see and writes
them into a clearly-delimited **managed block** in `$CODEX_HOME/config.toml`.
This happens on **both** execution paths, byte-for-byte identically: the
VSCode/IPC path via the TypeScript `CodexMcpProvisioner`
(`packages/nightgauge-sdk`), and the Go-direct (auto/CLI) spawn path via
the Go `codexprovision` package (`internal/execution/codexprovision`, #4041).
The Go-direct path also writes the provider-neutral AGENTS.md steering block
(#4028) into the worktree at the same point.

```toml
# >>> BEGIN NIGHTGAUGE MANAGED MCP >>>
# Managed by the Nightgauge pipeline (issue #4025). Servers inside these
# markers are regenerated from the project's .mcp.json on every Codex stage —
# edits here are overwritten. Define your own [mcp_servers.*] OUTSIDE the block.

[mcp_servers.github]
url = "https://api.githubcopilot.com/mcp/"
# <<< END NIGHTGAUGE MANAGED MCP <<<
```

Translation rules (mirrors the [Codex MCP docs](https://developers.openai.com/codex/mcp)):

- **http / sse servers** (`{ "type": "http", "url": "…" }`) → `url`. An
  `Authorization: Bearer ${VAR}` header maps to `bearer_token_env_var = "VAR"`;
  any other headers map to a `http_headers` inline table.
- **stdio servers** (`{ "command": "…", "args": [...], "env": {...} }`) →
  `command` / `args` / `env` / `cwd`.

Properties of the provisioning:

- **Auth-safe.** Codex credentials live in a separate file (`auth.json`); only
  `config.toml` is touched.
- **Idempotent & persisted.** Re-running produces byte-identical output, so the
  block is left in place (not stripped on cleanup) — exactly what `codex mcp add`
  would persist. Removing a server from `.mcp.json` removes it from the block on
  the next stage. Output is **deterministic regardless of JSON key order**:
  server tables and inline-table keys (`env`, `http_headers`) are both sorted, so
  the TypeScript and Go provisioners emit the same bytes and re-runs never thrash.
- **Non-destructive.** Everything outside the markers is preserved byte-for-byte.
  If you define your own `[mcp_servers.<name>]` **outside** the block, the
  pipeline detects the name collision and **skips** its own entry — your
  definition wins.
- **Opt-out.** Set `NIGHTGAUGE_CODEX_MCP_DISABLED=true` in the pipeline
  environment to disable Codex MCP provisioning entirely.

> **Known limitation (global config is shared).** `$CODEX_HOME/config.toml` is a
> machine-global file. The autonomous orchestrator runs Codex stages serially, so
> the managed block reflects the active repo's servers. True parallel Codex runs
> across **different** repos that share one `$CODEX_HOME` would have the
> last-writer's servers in the block. Point `CODEX_HOME` at a per-worktree
> directory if you need fully isolated parallel Codex runs.

> **Verifying end-to-end.** After a Codex stage runs, confirm the servers landed:
> `grep -A3 'BEGIN NIGHTGAUGE MANAGED MCP' "${CODEX_HOME:-$HOME/.codex}/config.toml"`.
> Codex's own `codex mcp list` will then include the provisioned servers.

### OpenCode (Experimental)

An `opencode` stage receives exactly the pipeline's MCP servers — the ones a
Claude stage gets from `.mcp.json` and `.claude/settings.json` — and no others
(#1626). Nightgauge writes them into the run's own per-run config, never into
your OpenCode config directory:

- **Read from the forge, not the worktree.** Both files are read at the head
  of the repository's default branch, so a server a stage added to `.mcp.json`
  does not start in the next stage without review. If the read fails, the
  stage gets no MCP server and a warning on stderr says why.
- **Your global OpenCode MCP servers are not inherited** (#1616). Runs are
  isolated from your own OpenCode config unless
  `opencode.inherit_user_config` is turned on.
- **Tool calls to a repository's own MCP server are blocked closed** by the
  plugin gate until a tool mapping exists; see
  [ADAPTER_MATRIX.md § 10. opencode](ADAPTER_MATRIX.md#10-opencode).

---

### Prerequisites

- Claude CLI installed and authenticated
- MCP server(s) installed locally or accessible via network
- Server definitions in the repository's `.mcp.json`

---

## Quick Setup

### Step 1: Configure the MCP Server

MCP servers are defined in `.mcp.json` at the repository root. Each server entry
specifies how to launch the server process or connect to it. The pipeline also
reads `mcpServers` in `.claude/settings.json`, but Claude Code itself does not,
so a server declared there is missing from your interactive sessions.

**Example: Filesystem server**

```json
{
  "mcpServers": {
    "filesystem": {
      "command": "npx",
      "args": ["-y", "@modelcontextprotocol/server-filesystem", "/path/to/project"]
    }
  }
}
```

**Example: Remote SSE server**

```json
{
  "mcpServers": {
    "my-api-server": {
      "type": "sse",
      "url": "http://localhost:3001/mcp"
    }
  }
}
```

### Step 2: Verify the Server is Reachable

```bash
# List available MCP tools from Claude's perspective
claude mcp list
```

You should see your server and its tools listed. Tool names follow the pattern
`mcp__<server-name>__<tool-name>`.

### Step 3: Grant Stage Permissions

Edit the SKILL.md for the stage(s) you want to extend. Add the MCP tool name(s)
to the `allowed-tools` frontmatter:

```yaml
---
name: nightgauge-feature-dev
allowed-tools: Read Write Edit Glob Grep Bash Task AskUserQuestion mcp__filesystem__read_file
  mcp__filesystem__write_file
---
```

> **Note:** Until issues #1725 and #1726 ship (per-stage MCP tool config via
> `.nightgauge/config.yaml`), editing SKILL.md directly is how you grant
> stage-level MCP permissions. This already works today.

---

## Per-Stage Control

Each pipeline stage runs as an isolated subagent with its own `allowed-tools`
list. This means you can grant MCP tools selectively — for example, allowing
database access only during `feature-dev`, or GitHub write access only during
`pr-create`. (Browser automation is deliberately **not** MCP-based in this
repo — see the note under Recipes below.)

### Stage-by-Stage Reference

| Stage              | SKILL.md location                             | Common MCP additions        |
| ------------------ | --------------------------------------------- | --------------------------- |
| `issue-pickup`     | `skills/nightgauge-issue-pickup/SKILL.md`     | project management tools    |
| `feature-planning` | `skills/nightgauge-feature-planning/SKILL.md` | filesystem, docs search     |
| `feature-dev`      | `skills/nightgauge-feature-dev/SKILL.md`      | filesystem, database        |
| `feature-validate` | `skills/nightgauge-feature-validate/SKILL.md` | test runners                |
| `pr-create`        | `skills/nightgauge-pr-create/SKILL.md`        | GitHub, Slack notifications |
| `pr-merge`         | `skills/nightgauge-pr-merge/SKILL.md`         | GitHub, deployment hooks    |

### Example: Database Introspection in Feature-Dev Only

In `skills/nightgauge-feature-dev/SKILL.md`:

```yaml
allowed-tools: Read Write Edit Glob Grep Bash Task AskUserQuestion
  mcp__postgres__query mcp__postgres__describe_table
```

All other stages keep their original `allowed-tools` list unchanged. The
repository's servers start with every Claude stage. `allowed-tools` is what lets
a stage call their tools without asking, and nobody is there to answer when a
stage asks.

---

## Recipes for Popular Servers

### Filesystem (`@modelcontextprotocol/server-filesystem`)

Provides structured file operations — useful when you want the agent to read
files outside the project root or perform safe, audited writes.

**Install**

```bash
npm install -g @modelcontextprotocol/server-filesystem
```

**Configure in `.mcp.json`**

```json
{
  "mcpServers": {
    "filesystem": {
      "command": "npx",
      "args": ["-y", "@modelcontextprotocol/server-filesystem", "/path/to/allowed/directory"]
    }
  }
}
```

**Add to SKILL.md**

```yaml
allowed-tools: Read Write Edit Glob Grep Bash Task mcp__filesystem__read_file
  mcp__filesystem__write_file mcp__filesystem__list_directory
```

---

### GitHub (`@modelcontextprotocol/server-github`)

Read and write GitHub resources — issues, PRs, file contents — without shelling
out to `gh`.

**Install**

```bash
npm install -g @modelcontextprotocol/server-github
```

**Configure in `.mcp.json`**

```json
{
  "mcpServers": {
    "github": {
      "command": "npx",
      "args": ["-y", "@modelcontextprotocol/server-github"],
      "env": {
        "GITHUB_PERSONAL_ACCESS_TOKEN": "<your-token>"
      }
    }
  }
}
```

> **Security**: Never hardcode tokens in committed config files. Use environment
> variable references (e.g. `"GITHUB_PERSONAL_ACCESS_TOKEN": "${GITHUB_TOKEN}"`)
> or inject via CI environment.

**Add to SKILL.md**

```yaml
allowed-tools: Read Write Edit Glob Grep Bash Task mcp__github__create_issue
  mcp__github__get_pull_request mcp__github__create_pull_request
```

---

### Browser automation — Playwright CLI, not an MCP server

Browser automation in this repo is **not** MCP-based. The
`nightgauge-verify-ui` skill (chained from `feature-validate` Phase 2.45)
drives a persistent headless browser with the Playwright CLI
([`@playwright/cli`](https://www.npmjs.com/package/@playwright/cli)) through
plain Bash — `open` / `goto` / `click` / `fill` / `snapshot` / `screenshot` /
`console` / `eval` / `close` — so no MCP server config and no
`mcp__playwright__*` entries in any stage's `allowed-tools` are needed. See
[skills/nightgauge-verify-ui/SKILL.md](../skills/nightgauge-verify-ui/SKILL.md)
for the flow-driving mechanics, including the console-error baseline pattern
(`console error` then `console error --clear` per step) and the Core Web
Vitals `PerformanceObserver` snippet (#4193).

---

### PostgreSQL (`@modelcontextprotocol/server-postgres`)

Read-only database introspection — useful for feature-dev stages that need to
understand schema before writing migrations.

**Install**

```bash
npm install -g @modelcontextprotocol/server-postgres
```

**Configure in `.mcp.json`**

```json
{
  "mcpServers": {
    "postgres": {
      "command": "npx",
      "args": ["-y", "@modelcontextprotocol/server-postgres", "${DATABASE_URL}"]
    }
  }
}
```

> **Security**: Use an environment variable reference for the connection string.
> Never commit credentials.

**Add to `feature-dev` SKILL.md only**

```yaml
allowed-tools: Read Write Edit Glob Grep Bash Task AskUserQuestion mcp__postgres__query
  mcp__postgres__describe_table
```

---

### Slack (`@modelcontextprotocol/server-slack`)

Post pipeline status updates to Slack channels.

**Install**

```bash
npm install -g @modelcontextprotocol/server-slack
```

**Configure in `.mcp.json`**

```json
{
  "mcpServers": {
    "slack": {
      "command": "npx",
      "args": ["-y", "@modelcontextprotocol/server-slack"],
      "env": {
        "SLACK_BOT_TOKEN": "${SLACK_BOT_TOKEN}",
        "SLACK_TEAM_ID": "${SLACK_TEAM_ID}"
      }
    }
  }
}
```

**Add to `pr-create` SKILL.md**

```yaml
allowed-tools: Read Write Edit Glob Grep Bash Task mcp__slack__post_message
  mcp__slack__list_channels
```

---

### Memory / Knowledge Graph (`@modelcontextprotocol/server-memory`)

Persist context across pipeline runs — useful when the pipeline spans multiple
days or needs to recall decisions from earlier stages.

**Install**

```bash
npm install -g @modelcontextprotocol/server-memory
```

**Configure in `.mcp.json`**

```json
{
  "mcpServers": {
    "memory": {
      "command": "npx",
      "args": ["-y", "@modelcontextprotocol/server-memory"]
    }
  }
}
```

**Add to any stage needing recall**

```yaml
allowed-tools: Read Write Edit Glob Grep Bash Task mcp__memory__create_entities
  mcp__memory__search_nodes mcp__memory__open_nodes
```

---

## Tool Name Conventions

MCP tool names follow a consistent pattern:

```
mcp__<server-name>__<tool-name>
```

Where `<server-name>` is the key from your `mcpServers` config (e.g.,
`filesystem`, `postgres`, `github`) and `<tool-name>` is the tool exposed by
that server (e.g., `read_file`, `query`, `create_pull_request`).

To discover exact tool names for any server:

```bash
# List all MCP tools available in the current Claude context
claude mcp list
```

---

## Security Considerations

- **Principle of least privilege**: Only add the specific MCP tools each stage
  needs. Do not add all tools to all stages.
- **Never commit credentials**: Use environment variable references in
  `.mcp.json` (`"${ENV_VAR}"`), not literal values.
- **Scope filesystem access**: When using the filesystem server, restrict the
  allowed path to the minimum necessary directory.
- **Read-only for planning stages**: Grant only read operations to
  `issue-pickup` and `feature-planning`; reserve write operations for
  `feature-dev` and later stages.
- **Commit `.mcp.json`**: A stage runs in a checkout of its own, so a file git
  ignores is not there. Put a value that differs between machines in an
  environment variable.

---

## Troubleshooting

### MCP server not found

```
Error: Unknown tool: mcp__filesystem__read_file
```

The server is not running or not configured. Check:

1. `claude mcp list` shows the server
2. The server name in `mcpServers` matches what appears in the tool name
3. The server process started without errors

### Tool not in `allowed-tools`

```
Tool mcp__github__create_issue is not in the allowed-tools list
```

Add the tool name to the `allowed-tools` frontmatter in the relevant SKILL.md.

### Credentials not injected

A stage is not given every credential in its environment. Name the variable in
[`NIGHTGAUGE_STAGE_ENV_ALLOW`](PIPELINE_EXECUTION.md#spawn-environment-inheritance-issue-91)
where Nightgauge starts.

In a session of your own, if `${ENV_VAR}` is not substituted, ensure the variable
is exported in your shell before launching the Claude CLI:

```bash
export GITHUB_TOKEN=<your-github-token>
claude ...
```

For CI, set the variable in your pipeline environment (GitHub Actions secrets,
etc.).

### Server crashes mid-stage

If an MCP server exits unexpectedly, the stage agent will receive tool-not-found
errors for subsequent calls. Check the server's stderr output. Most servers
write logs to stderr; redirect with:

```bash
npx @modelcontextprotocol/server-filesystem /path 2> /tmp/mcp-fs.log
```

---

## GitHub MCP Server (Native)

The GitHub MCP server provides native tool access for Claude's ad-hoc GitHub
interactions. It complements (does not replace) the Go binary deterministic
layer.

### Configuration

Project-scoped via `.mcp.json` at the repository root (committed to git so all
team members get the same setup):

```json
{
  "mcpServers": {
    "github": {
      "type": "http",
      "url": "https://api.githubcopilot.com/mcp/"
    }
  }
}
```

This uses the HTTP transport type rather than spawning a local process. No
personal access token is required in the config file.

### Authentication

Run `/mcp` in Claude Code and select GitHub to authenticate via OAuth.

### Responsibility Matrix

The GitHub MCP server handles exploratory, read-heavy operations. The Go binary
handles deterministic mutations that must succeed reliably.

| Operation                  | Tool      | Rationale                               |
| -------------------------- | --------- | --------------------------------------- |
| Read issue details         | MCP       | Ad-hoc, Claude-driven exploration       |
| Search code across repos   | MCP       | Exploratory, benefits from native tools |
| Review PR diffs            | MCP       | Requires reasoning about changes        |
| List PRs / issues          | MCP       | Quick lookups                           |
| Add issue to project board | Go binary | Deterministic, must succeed reliably    |
| Set board field values     | Go binary | Requires exact field IDs                |
| Epic completion check      | Go binary | Deterministic business logic            |
| blockedBy mutations        | Go binary | Deterministic relationship management   |
| Pipeline state transitions | Go binary | Deterministic state machine             |
| Sub-issue linking          | Go binary | Deterministic parent-child management   |

### Usage in Skills

Skills that interact with GitHub should include MCP tools in their
`allowed-tools`:

```yaml
allowed-tools: Read Grep Glob Bash(gh *) mcp__github__*
```

The `mcp__github__*` pattern allows all tools from the GitHub MCP server.

### MCP Output Limits

Set `MAX_MCP_OUTPUT_TOKENS` if working with large repositories:

```bash
export MAX_MCP_OUTPUT_TOKENS=50000
```

Default limit is 25,000 tokens. Warning threshold is 10,000 tokens.

---

## Related Documentation

- [Configuration Reference](CONFIGURATION.md) — Full
  `.nightgauge/config.yaml` schema
- [Skills README](../skills/README.md) — SKILL.md format and `allowed-tools`
  field reference
- [Contributing Guide](../CONTRIBUTING.md) — How to modify skills
- [Pipeline Execution](PIPELINE_EXECUTION.md) — How stages run as subagents
- [Security Standards](../standards/security.md) — Credential and input
  validation rules
