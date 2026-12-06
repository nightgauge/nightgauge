# Getting Started

This guide explains how to use Nightgauge with your AI coding assistant once
it is installed from the [README Quick Start](../README.md#quick-start).

## Prerequisites

Minimum versions and macOS and Linux install commands for each tool are in the
[README prerequisites table](../README.md#prerequisites).

- Git access to this repository
- One of the supported AI coding assistants:
  - Claude Code
  - GitHub Copilot
  - OpenAI Codex
  - Cursor IDE
  - Kiro IDE
- For Claude Code in a terminal: the `nightgauge` binary, from
  [Install the binary](../README.md#install-the-binary)

## Installation

Install and first-run steps live in one place, the
[README Quick Start](../README.md#quick-start):

- [Install the binary](../README.md#install-the-binary), required for terminal
  use
- [Terminal (Claude Code CLI)](../README.md#terminal-claude-code-cli): the
  ordered steps from GitHub authentication through the plugin install,
  `nightgauge doctor` and the first stage
- [VSCode Extension](../README.md#vscode-extension-recommended-ui)
- [Other AI assistants](../README.md#other-ai-assistants-copilot-codex-cursor-kiro):
  the `AGENTS.md` template and Cursor rules
- [OpenAI Codex CLI](../README.md#openai-codex-cli-beta-adapter): the beta
  adapter and its stage runner

## Usage

### Unified Stage Workflow

The Claude and Codex columns are execution adapters. Copilot and Cursor entries
below invoke portable Agent Skills; that portability does not imply the same
live end-to-end provider verification as the Claude path.

| Stage              | Claude Code                    | Codex CLI (Beta Adapter)                         | GitHub Copilot                                         | Cursor IDE                                             |
| ------------------ | ------------------------------ | ------------------------------------------------ | ------------------------------------------------------ | ------------------------------------------------------ |
| `issue-pickup`     | `/nightgauge-issue-pickup 42`  | `scripts/run-stage.sh codex issue-pickup 42`     | `Use skill nightgauge-issue-pickup for issue #42.`     | `Use skill nightgauge-issue-pickup for issue #42.`     |
| `feature-planning` | `/nightgauge-feature-planning` | `scripts/run-stage.sh codex feature-planning 42` | `Use skill nightgauge-feature-planning for issue #42.` | `Use skill nightgauge-feature-planning for issue #42.` |
| `feature-dev`      | `/nightgauge-feature-dev`      | `scripts/run-stage.sh codex feature-dev 42`      | `Use skill nightgauge-feature-dev for issue #42.`      | `Use skill nightgauge-feature-dev for issue #42.`      |
| `feature-validate` | `/nightgauge-feature-validate` | `scripts/run-stage.sh codex feature-validate 42` | `Use skill nightgauge-feature-validate for issue #42.` | `Use skill nightgauge-feature-validate for issue #42.` |
| `pr-create`        | `/nightgauge-pr-create`        | `scripts/run-stage.sh codex pr-create 42`        | `Use skill nightgauge-pr-create for issue #42.`        | `Use skill nightgauge-pr-create for issue #42.`        |
| `pr-merge`         | `/nightgauge-pr-merge`         | `scripts/run-stage.sh codex pr-merge 42`         | `Use skill nightgauge-pr-merge for issue #42.`         | `Use skill nightgauge-pr-merge for issue #42.`         |

Cross-reference:

- Adapter capability matrix: [ADAPTER_MATRIX.md](./ADAPTER_MATRIX.md)
- Skills catalog: [../skills/README.md](../skills/README.md)
- Codex runtime details:
  [../configs/codex/README.md](../configs/codex/README.md)

### Onboarding a Repository (Claude Code)

Run the onboarding skills in this order, in the repository being onboarded:

1. `/nightgauge:repo-init` — board, labels, fields, repository link and
   `.nightgauge/config.yaml`
2. `/nightgauge:smart-setup` — `AGENTS.md`, `CLAUDE.md`, routing and the
   `agent guidance` CI check (`/nightgauge:smart-setup --tier minimal` for a
   small repository)
3. `/nightgauge:issue-create` — file the first issues

To set up the board, fields and labels from the CLI instead of
`/nightgauge:repo-init`, for a user- or organization-owned repository, follow
[Set up a board for your repository](PROJECT_SETUP.md#set-up-a-board-for-your-repository).
A board is optional for single issues: `nightgauge doctor` warns (NGD011) until
one is linked.

**Non-interactive onboarding path.** For an agent or a terminal-only setup,
`nightgauge config init --detect` writes `.nightgauge/config.yaml` without the
slash commands:

```bash
nightgauge config init --detect [--owner-type org|user] [--out <path>] [--force] [--json]
```

It takes the owner and repository from the `origin` remote and writes the config
with no GitHub Project linked. Pass `--owner-type` when offline or
unauthenticated: without it the owner's account type is looked up on GitHub,
and the command writes nothing if that fails. Labels, fields and the board
still come from `/nightgauge:repo-init` or the CLI board setup above. Flags are in
[GO_BINARY.md](GO_BINARY.md#configuration).

**You type these slash commands yourself.** The onboarding skills are
user-invoked (`disable-model-invocation`, see the model invocation policy in
[.claude/rules/skills.md](../.claude/rules/skills.md#model-invocation-policy)):
they are not in the agent's skill list, so asking an agent in prose to "run
smart-setup" cannot start them. An agent asked to onboard a repository should
reply with the command for you to type, not follow the skill file by hand.

Make any repository AI-ready:

```bash
/smart-setup
```

This is an interactive command. You can request specific behaviors in natural
language:

- "Just audit what's missing" - Only report what exists and what's missing
- "Skip questions and use placeholders" - Generate docs without asking
  clarifying questions
- "Only create the docs directory" - Skip AGENTS.md and CLAUDE.md

### Update Docs Command (Claude Code)

_Included in `nightgauge@nightgauge-plugins`._

Keep documentation in sync with your codebase:

```bash
/update-docs
```

This is an interactive command. You can request specific behaviors in natural
language:

- "Just show me what's stale" - Report without making changes
- "Focus on the API docs" - Limit scope to specific documentation
- "Auto-fix simple issues" - Automatically fix obvious problems

### Choose an Adapter

The pipeline runs each stage through an adapter: `claude-headless` (the
default), `claude-sdk`, `codex`, `gemini`, `gemini-sdk`, `copilot`, `grok`
(xAI) and `opencode` (Experimental; hosted providers or a model server you run,
such as LM Studio or Ollama). Bring your own coding agent and model: pick one
with `--adapter`, `NIGHTGAUGE_ADAPTER`, or per stage with
`pipeline.stage_adapters.<stage>`. Prerequisites and trade-offs for each are in
[ADAPTER_GUIDE.md](ADAPTER_GUIDE.md); local model setup is in
[MULTI_BACKEND_SETUP.md § Local models through OpenCode](MULTI_BACKEND_SETUP.md#local-models-through-opencode-agentic).

### Using with Other AI Assistants

For AI assistants without native plugin support:

1. Copy
   [AI_SMART_SETUP.md](https://github.com/nightgauge/nightgauge/blob/main/AI_SMART_SETUP.md)
   to your repository
2. Ask your AI assistant: "Read AI_SMART_SETUP.md and follow the instructions"

## Verification

After installation, verify the setup:

### Claude Code

Run the read-only `/nightgauge:smart-setup` audit from
[step 5 of the terminal Quick Start](../README.md#terminal-claude-code-cli). You
should see a report of your repository's AI-readiness status.

### Other Tools

Check that the configuration files are being read by your AI assistant. Most
assistants will acknowledge the AGENTS.md file when you start a conversation.

### Codex CLI

Run:

```bash
scripts/run-stage.sh codex issue-pickup 42
```

You should see preflight checks and stage execution output for issue `#42`.

## Next Steps

- Review [ARCHITECTURE.md](./ARCHITECTURE.md) for repository structure
- See [CODE_STANDARDS.md](./CODE_STANDARDS.md) for contribution guidelines
- Check [TROUBLESHOOTING.md](./TROUBLESHOOTING.md) if you encounter issues

## Author

nightgauge
