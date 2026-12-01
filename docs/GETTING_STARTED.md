# Getting Started

This guide explains how to install and use the nightgauge for your AI
coding assistant.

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
- For Claude Code in a terminal: the `nightgauge` binary, installed below

## Installation

### Claude Code (Recommended)

Install the `nightgauge` binary first. It is required: skills call it directly,
and binary-backed hooks do nothing without it.

```bash
brew install --cask nightgauge/tap/nightgauge    # macOS
# or, with Go 1.27.4+ and $GOPATH/bin on PATH:
go install github.com/nightgauge/nightgauge/cmd/nightgauge@latest
```

Confirm it with `nightgauge doctor`. [GO_BINARY.md](GO_BINARY.md) has release
binaries and the full install matrix.

Then add the marketplace and install the plugin. It includes the pipeline and
utility commands, including smart setup and documentation maintenance:

```bash
claude plugin marketplace add https://github.com/nightgauge/nightgauge.git#stable
claude plugin install nightgauge@nightgauge-plugins
```

These commands are the only route that has been run and shown to install the
plugin, in a scratch `CLAUDE_CONFIG_DIR` on the Claude Code version that
`internal/adaptercompat/manifests/claude-headless.json` pins, and
`scripts/check-plugin-install-docs.sh` re-runs them. Editing `settings.json`
alone does not: the CLI then reports the plugin not found in the marketplace, and
neither `claude -p` nor a logged-out interactive startup materializes it. An
authenticated interactive startup has not been checked.

### GitHub Copilot, OpenAI Codex, Cursor, and Kiro

Copy the AGENTS.md template to your repository:

```bash
curl -o AGENTS.md https://raw.githubusercontent.com/nightgauge/nightgauge/main/standards/AGENTS_TEMPLATE.md
```

These tools consume the tool-neutral `AGENTS.md` contract. Claude Code projects
add a thin `CLAUDE.md` containing `@AGENTS.md` plus any Claude-only behavior.

### OpenAI Codex

#### Codex CLI Quickstart (Beta Adapter)

Codex currently supports the core Nightgauge pipeline via adapter wrappers.

Prerequisites:

- Node.js 24+ (see the repository's `.nvmrc`)
- `gh` authenticated (`gh auth status`)
- Built Nightgauge SDK CLI output

From the repository root:

```bash
# Build the SDK once
npm run -w @nightgauge/sdk build

# Run the full issue-to-PR path
scripts/run-stage.sh codex issue-pickup 42
scripts/run-stage.sh codex feature-planning 42
scripts/run-stage.sh codex feature-dev 42
scripts/run-stage.sh codex feature-validate 42
scripts/run-stage.sh codex pr-create 42
scripts/run-stage.sh codex pr-merge 42
```

Known beta limitations:

- Queue/project-sync and some plugin-level automations remain Claude-first
- Wrappers require built SDK output:
  `npm run -w @nightgauge/sdk build`

### Cursor IDE

Copy the Cursor rules:

```bash
mkdir -p .cursor/rules
curl -o .cursor/rules/nightgauge-standards.mdc https://raw.githubusercontent.com/nightgauge/nightgauge/main/configs/cursor/nightgauge-standards.mdc
```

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

```text
/smart-setup - just show me what's missing
```

You should see a report of your repository's AI-readiness status.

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
