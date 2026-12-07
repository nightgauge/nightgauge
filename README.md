<div align="center">

<a href="https://nightgauge.dev"><img src="packages/nightgauge/resources/nightgauge-icon.png" width="96" alt="Nightgauge logo"></a>

# Nightgauge

**Work the day shift. Ship the night shift.**

An open-source, local-first issue-to-PR pipeline for AI coding agents,<br>
with a quality gate at every stage between the issue and the merge.

[![CI](https://github.com/nightgauge/nightgauge/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/nightgauge/nightgauge/actions/workflows/ci.yml?query=branch%3Amain)
[![CodeQL](https://github.com/nightgauge/nightgauge/actions/workflows/codeql.yml/badge.svg?branch=main)](https://github.com/nightgauge/nightgauge/actions/workflows/codeql.yml?query=branch%3Amain)
[![Release](https://img.shields.io/github/v/release/nightgauge/nightgauge?sort=semver&label=release)](https://github.com/nightgauge/nightgauge/releases/latest)
[![Open VSX](https://img.shields.io/open-vsx/v/nightgauge/nightgauge?label=Open%20VSX)](https://open-vsx.org/extension/nightgauge/nightgauge)
[![Open VSX downloads](https://img.shields.io/open-vsx/dt/nightgauge/nightgauge?label=downloads)](https://open-vsx.org/extension/nightgauge/nightgauge)
[![License: Apache 2.0](https://img.shields.io/badge/license-Apache_2.0-blue.svg)](LICENSE)
[![Go 1.27](https://img.shields.io/badge/Go-1.27-00ADD8?logo=go&logoColor=white)](go.mod)

[Website](https://nightgauge.dev) ·
[Quick start](#quick-start) ·
[How it works](#the-pipeline) ·
[Adapters](#adapters) ·
[Docs](#documentation) ·
[Releases](https://github.com/nightgauge/nightgauge/releases) ·
[Contributing](CONTRIBUTING.md)

<img src="docs/images/demo.gif" width="800" alt="31-second tour: an issue goes in, six gated stages run, a pull request comes out, watched from VS Code, the dashboard and chat">

</div>

## What you get

<table>
<tr>
<td width="33%" valign="top">

**One issue in, one PR out.** Six stages take a GitHub issue from pickup
through planning, implementation and validation to a merged pull request.

</td>
<td width="33%" valign="top">

**Gates, not vibes.** Every stage is checked by deterministic
[quality gates](#quality-gates), not just a model saying it worked.

</td>
<td width="33%" valign="top">

**Budgets and guardrails.** Turn, wall-clock and token limits are enforced
outside the model, and a stage that breaches one is stopped.

</td>
</tr>
<tr>
<td valign="top">

**Bring your own agent.** Claude Code is the primary path; Codex is beta;
Gemini CLI, Copilot CLI and OpenCode are experimental. See
[Adapters](#adapters).

</td>
<td valign="top">

**Watch it anywhere.** VS Code dashboard and board views, the CLI, and live
status in Discord, Slack or Mattermost.

</td>
<td valign="top">

**Local-first and Apache-2.0.** Runs on your machine with your credentials.
No account and no hosted service required.

</td>
</tr>
</table>

## Open-source and local-first

Everything in this repository is Apache-2.0 licensed. The VS Code extension,
SDK, portable skills, Claude plugin, and Go binary run locally using model and
forge credentials you control. No Nightgauge account or hosted service is
required, and cloud connectivity is disabled by default: nothing about your
work is sent until you turn it on. With it on, run telemetry is opt-out (on by
default, disclosed on first run, one line of config to stop — see
[docs/TELEMETRY_PRIVACY.md](docs/TELEMETRY_PRIVACY.md) for what is sent, when
and why).

Optional services may integrate through public contracts, but their private
implementations and commercial plans are outside this repository. See
[VISION.md](VISION.md) and [docs/PRODUCT_OVERVIEW.md](docs/PRODUCT_OVERVIEW.md).

## Prerequisites

Have these in place before installing — the pipeline orchestrates tools you
already use rather than replacing them. This is the one prerequisites list; the
other guides link here.

| Tool                    | Minimum        | macOS                                             | Linux (Ubuntu 24.04+)                                             | Needed for                                                                    |
| ----------------------- | -------------- | ------------------------------------------------- | ----------------------------------------------------------------- | ----------------------------------------------------------------------------- |
| **`nightgauge` binary** | latest release | `brew install --cask nightgauge/tap/nightgauge`   | [Release tarball](#install-the-binary)                            | Required: skills and hooks call it. The VSCode extension bundles a copy       |
| **git**                 | 2.43 (tested)  | `xcode-select --install`                          | `sudo apt install git`                                            | Branching and commits                                                         |
| **gh CLI**              | 2.45 (tested)  | `brew install gh`                                 | `sudo apt install gh`                                             | Issues, PRs and the project board ([token scopes](#terminal-claude-code-cli)) |
| **Claude Code**         | 2.1.223        | `curl -fsSL https://claude.ai/install.sh \| bash` | `curl -fsSL https://claude.ai/install.sh \| bash`                 | Stage execution — bring your own subscription/keys; nothing is proxied        |
| **Go**                  | 1.27.4         | `brew install go`                                 | [go.dev/dl](https://go.dev/dl/) (distribution packages are older) | Only for `go install` or a source build                                       |
| **Node.js**             | 24             | `brew install node@24`                            | `nvm install 24` ([nvm](https://github.com/nvm-sh/nvm))           | Only for SDK and extension builds and the Codex adapter                       |

Claude Code, Go and Node.js minimums are the floors the code enforces
(`internal/adaptercompat/manifests/claude-headless.json`, `go.mod`, `.nvmrc`).
git and gh have no enforced floor; their column is the oldest version tested,
from Ubuntu 24.04 and Homebrew. Claude Code also installs with
`npm install -g @anthropic-ai/claude-code`, and other
[adapters](#adapters) can replace it.

You also need **a GitHub repository with issues**, the pipeline's unit of work.
A **GitHub Projects v2 board**, with `.nightgauge/config.yaml` pointing at it,
drives the autonomous scheduler and board views; single issues run without one,
and `nightgauge doctor` reports a missing board as a warning (NGD011), not an
error. [Set up a board for your repository](docs/PROJECT_SETUP.md#set-up-a-board-for-your-repository)
creates the board, its fields and the pipeline's labels from the CLI.

**Platform support:** macOS is the primary end-to-end tested platform. Packaged
Linux amd64 CLI and VSIX binaries are tested on Debian and Alpine; live
provider-driven Linux pipelines still have less coverage. Windows is not
currently supported; use WSL2.

## Quick Start

### Install the binary

The `nightgauge` binary is required for terminal use. Skills call it directly, so
without it a slash command fails at its first `nightgauge` call.

```bash
brew install --cask nightgauge/tap/nightgauge    # macOS
# or, with Go 1.27.4+ and $GOPATH/bin on PATH:
go install github.com/nightgauge/nightgauge/cmd/nightgauge@latest
```

On Linux (amd64), install the latest release tarball with an authenticated
`gh` (`gh auth login`). Keep the archive's files together: the binary finds its
script payloads (`opencode-plugin/`, `git-hooks/`) beside it, and resolves the
symlink to get there. Stage skills come from the Claude plugin, not the archive.

```bash
cd "$(mktemp -d)"
gh release download --repo nightgauge/nightgauge \
  --pattern '*_linux_amd64.tar.gz' --pattern checksums.txt
sha256sum --ignore-missing -c checksums.txt
mkdir -p ~/.local/share/nightgauge ~/.local/bin
tar -xzf nightgauge_*_linux_amd64.tar.gz -C ~/.local/share/nightgauge
ln -sf ~/.local/share/nightgauge/nightgauge ~/.local/bin/nightgauge
```

Put `~/.local/bin` on `PATH` if it is not already.

Or build it from source:

```bash
git clone https://github.com/nightgauge/nightgauge.git
cd nightgauge
go install ./cmd/nightgauge
```

Confirm it with `nightgauge doctor`, which exits 0 when healthy, 1 with warnings
and 2 when broken.

Signed release binaries and checksums are available from
[GitHub Releases](https://github.com/nightgauge/nightgauge/releases). See
[docs/GO_BINARY.md](docs/GO_BINARY.md) for the full install matrix.

### VSCode Extension (Recommended UI)

The full Nightgauge experience with visual dashboard, project board
integration, batch processing, and one-click pipeline execution.

Install **Nightgauge** from
[Open VSX](https://open-vsx.org/extension/nightgauge/nightgauge), which
selects the build for your platform automatically and is the default registry in
VSCodium, Cursor, Windsurf and Gitpod. In VS Code itself, install the `.vsix` for
your platform from the
[latest release](https://github.com/nightgauge/nightgauge/releases/latest) with
`code --install-extension <file>.vsix`. Target-specific VSIXs
are also available from the GitHub Release; **Extensions → … → Install from
VSIX** installs one manually. Building locally or running `dev-install.sh` is
for extension development and intentionally produces a non-release build.

**Features:**

- Visual pipeline status with real-time progress
- GitHub Project board integration (Ready/In Progress/In Review views)
- Batch pipeline execution for multiple issues
- Token usage tracking and cost analytics
- Configurable notifications and sounds — live-updating pipeline status in
  [Discord](docs/CONFIGURATION.md#discord-notifications),
  [Slack](docs/SLACK_INTEGRATION.md) or
  [Mattermost](docs/MATTERMOST_INTEGRATION.md)

### Terminal (Claude Code CLI)

The terminal path works the same on macOS and Linux. Follow the steps in order.

1. **Install the prerequisites** from the [table above](#prerequisites).

2. **Authenticate GitHub with the right scopes.** The pipeline's token needs
   `repo` and `project`; `nightgauge doctor` also warns without `read:org`
   ([NGD006](docs/DOCTOR.md#ngd006)). A default `gh auth login` grants `repo`
   and `read:org` but not `project`, so add it:

   ```bash
   gh auth login
   gh auth refresh -h github.com -s project
   gh auth status    # the token scopes line should list project
   ```

3. **[Install the binary](#install-the-binary).** On Linux the release
   download uses the `gh` login from step 2.

4. **Install the Claude Code plugin** and confirm the binary is found:

   ```bash
   # Confirm the binary is installed
   nightgauge doctor

   # Add the marketplace
   claude plugin marketplace add https://github.com/nightgauge/nightgauge.git#stable

   # Install the Nightgauge plugin
   claude plugin install nightgauge@nightgauge-plugins
   ```

5. **Check the environment** with `nightgauge doctor` again. It exits 0 when
   healthy, 1 with warnings and 2 when broken, and names each failing check.
   Then start `claude` in your repository and run
   `/nightgauge:smart-setup - just show me what's missing` for a read-only
   audit of what the repository still needs.

6. **Point at your board (optional).** Only the scheduler and board views need
   it; single issues run without it, and doctor only warns (NGD011). To create
   the board, its fields and labels, follow
   [PROJECT_SETUP.md](docs/PROJECT_SETUP.md#set-up-a-board-for-your-repository).
   To link an existing board, in the target repository:

   ```yaml
   # .nightgauge/config.yaml
   project:
     number: 10 # your GitHub Project number, from its URL
   ```

7. **Write an issue in the expected format**, with a `## Acceptance Criteria`
   checklist the stages verify against. See
   [Issue Structure](docs/ISSUE_TO_PR_WORKFLOW.md#12-issue-structure-automatic).

8. **Know which issues are picked up.** The pipeline works an issue only when a
   user with write access or higher authored it, or applied the
   `pipeline:approved` label after its last edit (label approval needs a
   `github_auth.app` installation, and any later edit voids it). Other issues are
   skipped. See [trusted_bots](docs/CONFIGURATION.md#trusted_bots) and the
   [eligibility gate](docs/AUTONOMOUS_ORCHESTRATOR.md#eligibility-gate-270-2130).

9. **Run the first stage.** Start `claude` in the repository and pick up an
   issue; each stage hands off to the next:

   ```bash
   /nightgauge:issue-pickup 42
   ```

A Homebrew, tarball, `go install` or source-build install finds its stage
skills in the plugin's marketplace clone,
`~/.claude/plugins/marketplaces/nightgauge-plugins/skills` (under
`$CLAUDE_CONFIG_DIR` when set). Either way, run `nightgauge doctor` again after the
install: its `skills` check names the directory it resolved. To use a different
tree, run `export NIGHTGAUGE_SKILLS_ROOT=<dir>` with `<dir>` containing
`nightgauge-issue-pickup/SKILL.md`.

`#stable` moves only when a release is published. Updates are manual unless you
enable auto-update under `/plugin` > Marketplaces. To update, run these and
restart Claude Code. [Plugin README](claude-plugins/nightgauge/README.md#updates)
covers moving an older install.

```bash
claude plugin marketplace update nightgauge-plugins
claude plugin update nightgauge@nightgauge-plugins
```

### Other AI assistants (Copilot, Codex, Cursor, Kiro)

These tools read the tool-neutral `AGENTS.md` contract. Copy the template into
your repository; Claude Code projects add a thin `CLAUDE.md` containing
`@AGENTS.md` plus any Claude-only behavior.

```bash
curl -o AGENTS.md https://raw.githubusercontent.com/nightgauge/nightgauge/main/standards/AGENTS_TEMPLATE.md
```

For Cursor, also copy the rules:

```bash
mkdir -p .cursor/rules
curl -o .cursor/rules/nightgauge-standards.mdc https://raw.githubusercontent.com/nightgauge/nightgauge/main/configs/cursor/nightgauge-standards.mdc
```

To run the pipeline stages from Codex, follow
[OpenAI Codex CLI (Beta Adapter)](#openai-codex-cli-beta-adapter) below.

<details>
<summary><strong>Other ways to run it: Grok Build, Codex CLI, Copilot CLI, local models</strong></summary>

### Grok Build TUI

```bash
# Home copy ($GROK_HOME/skills, default ~/.grok/skills) plus grok plugin install
./scripts/install-agent-skills.sh --grok-only
```

Skills then resolve as `/nightgauge-issue-create` (canonical names) or
`/issue-create` when loaded via the plugin. `dev-install.sh` and the
VS Code extension activate path install the same tree.

### OpenAI Codex CLI (Beta Adapter)

Codex support is available through skills and the unified stage runner.

Install Codex skills into `$CODEX_HOME/skills/` (default `~/.codex/skills/`) from a checkout, or with
`Nightgauge: Setup Codex Skills` in VS Code (both install the same tree):

```bash
./scripts/install-agent-skills.sh --codex-only
```

Codex loads each skill and exposes it as `$<skill-name>`:

```text
$nightgauge-issue-pickup 42
$nightgauge-feature-planning 42
$nightgauge-feature-dev 42
$nightgauge-feature-validate 42
$nightgauge-pr-create 42
$nightgauge-pr-merge 42
```

Run stages directly with the unified stage runner. This path needs a clone of
this repository and Node.js 24:

```bash
# Install dependencies and build the SDK CLI once (from repo root)
npm ci
npm run -w @nightgauge/sdk build

# Run core pipeline stages — scripts/run-stage.sh <adapter> <stage> <issue>
scripts/run-stage.sh codex issue-pickup 42
scripts/run-stage.sh codex feature-planning 42
scripts/run-stage.sh codex feature-dev 42
scripts/run-stage.sh codex feature-validate 42
scripts/run-stage.sh codex pr-create 42
scripts/run-stage.sh codex pr-merge 42
```

Migration note:

- The per-tool wrapper scripts under `configs/codex/commands/*.sh` were removed.
  `scripts/run-stage.sh <adapter> <stage> <issue>` is the single
  supported entry point for non-Claude adapters.
- See `docs/MIGRATION.md` for the removal history and adapter mapping.

### Codex CLI Beta Scope

- All six pipeline stage entry points are available via
  `scripts/run-stage.sh codex <stage> <issue>`; Codex remains beta while the
  complete live-provider matrix is expanded
- Every pipeline skill is available in Codex as `$nightgauge-<name>`
- Queue/project-sync and some plugin-level automations remain Claude-first
- The Codex adapter depends on built SDK output:
  `npm run -w @nightgauge/sdk build`

### Adapter Switching Workflow (Claude <-> Codex)

Both paths use the same stage contract and context artifacts. Mid-issue
switching is a supported beta workflow; inspect the handoff files before
continuing because it has less live coverage than a single-provider run.

1. Run a stage in Claude or Codex.
2. Confirm handoff files in `nightgauge layout path pipeline` and plans in
   `nightgauge layout path plans` (per-clone, in the git directory).
3. Continue with the next stage in the other adapter.

Example:

```bash
# Start in Codex
scripts/run-stage.sh codex issue-pickup 42
scripts/run-stage.sh codex feature-planning 42

# Continue in Claude (same issue + branch)
/nightgauge:feature-dev
/nightgauge:pr-create
```

If a Codex stage fails, rebuild the SDK output and retry:

```bash
# Restore the SDK CLI runtime
npm run -w @nightgauge/sdk build
```

Then continue in Claude commands if needed and finish the pipeline.

### GitHub Copilot CLI (Experimental Adapter)

Copilot is available as an experimental agentic execution adapter via the VSCode
extension and SDK. It routes pipeline stages through the `copilot` CLI
subprocess, but it has not completed Nightgauge's live six-stage provider
verification matrix. Keep a proven Claude or Codex adapter available as a
fallback.

**Prerequisites:**

```bash
npm install -g @github/copilot-cli
gh auth login  # or set GH_TOKEN env var
```

**Configure in `.nightgauge/config.yaml`:**

```yaml
ui:
  core:
    adapter: copilot
copilot:
  # model: "provider-model-id" # optional; omit to use the CLI default
```

> **Cost model**: Copilot plans and premium-request multipliers change over
> time. Check your current GitHub plan and the Copilot CLI's usage reporting. See
> [docs/CONFIGURATION.md](docs/CONFIGURATION.md#copilot-adapter-environment-variables)
> for all configuration options.

### Local models

Local models run through the OpenCode adapter against any OpenAI-compatible
server (LM Studio, Ollama, oMLX, MTPLX, …). The chat-only `openai-compatible`
backend serves evaluation, judging and summarization on the same kind of
server. See
[docs/MULTI_BACKEND_SETUP.md](docs/MULTI_BACKEND_SETUP.md#local-models-opencode)
for setup and
[docs/CONFIGURATION.md](docs/CONFIGURATION.md#openai-compatible-adapter-environment-variables)
for the judge's configuration.

</details>

### Adapter Scope (verified July 22, 2026)

| Capability Group                                                          | Status    | Notes                                                             |
| ------------------------------------------------------------------------- | --------- | ----------------------------------------------------------------- |
| Six core issue-to-PR stages (`issue-pickup` -> `pr-merge`)                | Supported | Available in Claude commands and the Codex adapter                |
| Utility accelerators (`test-gen`, `issue-create`, `doc-gen`)              | Beta      | Useful but not required for core stage completion                 |
| Queue/project-sync orchestration (`queue`, `project-sync`, backlog flows) | Deferred  | Claude-first automations; use manual GitHub updates in Codex path |

### Standalone Skills (Advanced)

Skills work with any AI tool supporting the
[Agent Skills](https://agentskills.io) specification:

| AI Tool            | Installation                                     |
| ------------------ | ------------------------------------------------ |
| **GitHub Copilot** | Copy `skills/nightgauge-*/` to `.github/skills/` |
| **OpenAI Codex**   | Copy to `~/.codex/skills/`                       |
| **Grok Build TUI** | Copy to `~/.grok/skills/`                        |
| **Cursor IDE**     | Copy to `.cursor/skills/`                        |

---

## Adapters

Nightgauge includes **8 provider adapters** across three categories. Five have
agentic tool loops and can be selected for pipeline execution; three are
chat-completion-only and are limited to evaluation, judging, and summarization.

| Adapter            | Pipeline role                                | Release confidence                    |
| ------------------ | -------------------------------------------- | ------------------------------------- |
| Claude Headless    | Agentic pipeline execution                   | Recommended; primary tested path      |
| Claude SDK         | Agentic pipeline execution for SDK consumers | Advanced, optional integration        |
| Codex CLI          | Agentic pipeline execution                   | **Beta**; strong automated coverage   |
| Gemini CLI         | Agentic pipeline execution                   | **Experimental**; live matrix pending |
| GitHub Copilot CLI | Agentic pipeline execution                   | **Experimental**; live matrix pending |
| Gemini SDK         | Evaluation/judging/summarization only        | Chat-completion-only                  |
| OpenCode           | Agentic, hosted or local models              | **Experimental**                      |
| OpenAI-compatible  | Evaluation/judging/summarization only        | Chat-completion-only                  |

The VS Code extension uses the separately installed Claude CLI for its Claude
adapter. It does not bundle Anthropic's Agent SDK. Direct Agent SDK mode is an
optional integration for `@nightgauge/sdk` consumers who install that peer
dependency themselves after reviewing Anthropic's terms.

Agentic adapters implement the shared six-stage contract and compatible context
files, so they can switch between stages on the same branch. Only Claude
Headless is the primary dogfooded path today. Codex is beta; Gemini CLI and
Copilot remain experimental until their live provider-matrix runs are recorded.
Chat-completion-only adapters are rejected at pipeline dispatch because they
cannot edit files, run shell commands, or call `gh`.

**[Adapter Selection Guide](docs/ADAPTER_GUIDE.md)** — Which adapter to choose,
setup instructions, env vars, and troubleshooting for each adapter.

**[Adapter Capability Matrix](docs/ADAPTER_MATRIX.md)** — Technical audit of
adapter capabilities with code-level verification.

---

## The Pipeline

```mermaid
flowchart LR
    A["<b>issue-pickup</b><br/>claim issue<br/>create branch<br/>extract specs"] --> B["<b>feature-planning</b><br/>read docs<br/>design PLAN.md<br/>get approval"]
    B --> C["<b>feature-dev</b><br/>implement the<br/>approved plan"]
    C --> D["<b>feature-validate</b><br/>build and test<br/>validation"]
    D --> E["<b>pr-create</b><br/>pre-flight checks<br/>link the issue"]
    E --> F["<b>pr-merge</b><br/>address reviews<br/>merge"]
```

### Why This Matters

| Traditional AI Coding         | Nightgauge                            |
| ----------------------------- | ------------------------------------- |
| AI jumps straight to code     | AI reads documentation first          |
| Requirements lost in chat     | Requirements tracked in PLAN.md       |
| Quality varies by prompt      | Quality enforced at each step         |
| Context lost between sessions | Context preserved in plan files       |
| PRs lack proper linking       | PRs auto-link issues with "Closes #X" |

---

## Pipeline Stages

### Stage Invocations by Tool

Use the same six-stage workflow in every supported tool:

| Stage              | Claude Code                    | Codex CLI (Beta Adapter)                         | GitHub Copilot                                         | Cursor IDE                                             |
| ------------------ | ------------------------------ | ------------------------------------------------ | ------------------------------------------------------ | ------------------------------------------------------ |
| `issue-pickup`     | `/nightgauge:issue-pickup 42`  | `scripts/run-stage.sh codex issue-pickup 42`     | `Use skill nightgauge-issue-pickup for issue #42.`     | `Use skill nightgauge-issue-pickup for issue #42.`     |
| `feature-planning` | `/nightgauge:feature-planning` | `scripts/run-stage.sh codex feature-planning 42` | `Use skill nightgauge-feature-planning for issue #42.` | `Use skill nightgauge-feature-planning for issue #42.` |
| `feature-dev`      | `/nightgauge:feature-dev`      | `scripts/run-stage.sh codex feature-dev 42`      | `Use skill nightgauge-feature-dev for issue #42.`      | `Use skill nightgauge-feature-dev for issue #42.`      |
| `feature-validate` | `/nightgauge:feature-validate` | `scripts/run-stage.sh codex feature-validate 42` | `Use skill nightgauge-feature-validate for issue #42.` | `Use skill nightgauge-feature-validate for issue #42.` |
| `pr-create`        | `/nightgauge:pr-create`        | `scripts/run-stage.sh codex pr-create 42`        | `Use skill nightgauge-pr-create for issue #42.`        | `Use skill nightgauge-pr-create for issue #42.`        |
| `pr-merge`         | `/nightgauge:pr-merge`         | `scripts/run-stage.sh codex pr-merge 42`         | `Use skill nightgauge-pr-merge for issue #42.`         | `Use skill nightgauge-pr-merge for issue #42.`         |

Cross-reference:

- Adapter capability matrix: [docs/ADAPTER_MATRIX.md](docs/ADAPTER_MATRIX.md)
- Codex parity status:
  [docs/decisions/003-codex-adapter-feature-parity.md](docs/decisions/003-codex-adapter-feature-parity.md)
- Skills catalog: [skills/README.md](skills/README.md)
- Codex runtime details: [configs/codex/README.md](configs/codex/README.md)

### 1. Issue Pickup

**Claim a GitHub issue and set up your development environment.**

```bash
/nightgauge:issue-pickup        # Auto-select highest priority issue
/nightgauge:issue-pickup 42     # Pick up specific issue
```

What it does:

- Selects issue using 7-tier priority algorithm (or manual selection)
- Extracts requirements, acceptance criteria, and technical notes
- Creates properly-named branch (`feat/42-add-user-auth`)
- Assigns issue and updates status labels
- Sets Start/Target dates in project board (if `auto_dates: true`)

### 2. Feature Planning

**Design implementation by reading documentation first.**

```bash
/nightgauge:feature-planning
```

What it does:

- Reads `docs/` folder to understand existing patterns
- Analyzes codebase architecture
- Creates `<issue>-<title>.md` in the clone's plans directory
  (`nightgauge layout path plans`) with:
  - Implementation phases
  - File change summary
  - Test strategy
  - Acceptance criteria checklist
- **Requires user approval before implementation**

### 3. Feature Development

**Implement features following the approved plan.**

```bash
/nightgauge:feature-dev
```

What it does:

- Follows PLAN.md phases exactly
- Runs parallel subagents for independent files
- Executes quality review before completion:
  - Code correctness check
  - Security vulnerability scan
  - Test coverage analysis
  - Documentation sync verification

### 4. Feature Validation

**Verify implementation with build, tests, and manual checklists.**

```bash
/nightgauge:feature-validate
/nightgauge:feature-validate --auto-pass  # Skip manual checklists (admin only)
```

What it does:

- **Phase 1**: Runs automated tests (unit, integration)
- **Phase 1.5**: Build verification (HARD GATE - cannot be bypassed)
- **Phase 2**: Generates manual test checklist from acceptance criteria
- **Phase 3**: User confirms manual testing complete

### 5. PR Create

**Create pull request with proper format and quality checks.**

```bash
/nightgauge:pr-create
/nightgauge:pr-create --draft    # Create as draft PR
```

What it does:

- Runs pre-flight validation (tests, no uncommitted changes)
- Generates PR description from commits and plan
- Links issue with "Closes #X"
- Requests appropriate reviewers

### 6. PR Merge

**Address review feedback and complete the pipeline.**

```bash
/nightgauge:pr-merge
/nightgauge:pr-merge --admin     # Bypass branch protection
```

What it does:

- Waits for CI checks to complete
- Parses and categorizes review comments
- Auto-fixes minor issues (typos, formatting)
- Asks about major issues before proceeding
- Squash merges and cleans up branches

---

## Quality Gates

The pipeline enforces quality at every step:

| Gate                        | Enforced By      | What It Checks                          |
| --------------------------- | ---------------- | --------------------------------------- |
| **Requirements captured**   | issue-pickup     | Extracts acceptance criteria from issue |
| **Docs read first**         | feature-planning | Reads docs/ before designing            |
| **Plan approved**           | feature-planning | User must approve PLAN.md               |
| **Implementation reviewed** | feature-dev      | 4 parallel review subagents             |
| **Build passes**            | feature-validate | Build verification (hard gate)          |
| **Tests pass**              | feature-validate | Unit and integration tests              |
| **Manual verification**     | feature-validate | Checklist from acceptance criteria      |
| **Criteria met**            | pr-create        | Checklist verification                  |
| **No plan drift**           | pr-create        | Compares implementation to plan         |

---

## Architecture

### Product Layers

```
┌─────────────────────────────────────────────────────────────────┐
│                    USER INTERFACES                               │
├─────────────────────────────────────────────────────────────────┤
│  VSCode Extension          │  CLI Adapters                      │
│  (packages/nightgauge) │  (claude-plugins + configs/codex) │
│  Primary UX                │  Alternative UX                    │
└─────────────────────────────────────────────────────────────────┘
                              │
                              ▼
┌─────────────────────────────────────────────────────────────────┐
│                    ORCHESTRATION LAYER                           │
├─────────────────────────────────────────────────────────────────┤
│  Nightgauge SDK (packages/nightgauge-sdk)                             │
│  - Pipeline state management                                    │
│  - Context file I/O                                             │
│  - Claude Agent SDK integration                                 │
└─────────────────────────────────────────────────────────────────┘
                              │
                              ▼
┌─────────────────────────────────────────────────────────────────┐
│                    INSTRUCTION LAYER                             │
├─────────────────────────────────────────────────────────────────┤
│  Skills (skills/nightgauge-*)                                      │
│  - Portable SKILL.md files                                      │
│  - Work with any AI tool                                        │
│  - Define "what" not "how"                                      │
└─────────────────────────────────────────────────────────────────┘
```

### Context-Isolated Pipeline

Each pipeline step runs as a fresh subagent with minimal context, passing
structured JSON handoff files instead of accumulated conversation history.

```mermaid
flowchart LR
    subgraph "Stage 1"
        A[issue-pickup]
    end
    subgraph "Stage 2"
        B[feature-planning]
    end
    subgraph "Stage 3"
        C[feature-dev]
    end
    subgraph "Stage 4"
        D[feature-validate]
    end
    subgraph "Stage 5"
        E[pr-create]
    end
    subgraph "Stage 6"
        F[pr-merge]
    end

    A -->|"issue-{N}.json"| B
    B -->|"planning-{N}.json"| C
    C -->|"dev-{N}.json"| D
    D -->|"validate-{N}.json"| E
    E -->|"pr-{N}.json"| F
    F -->|"cleanup"| G[🗑️]
```

**Benefits:**

| Benefit         | Description                                                    |
| --------------- | -------------------------------------------------------------- |
| **Speed**       | Each step starts fresh—no parsing 100K+ of accumulated history |
| **Reliability** | Failed steps can be retried without re-running earlier phases  |
| **Quality**     | Focused context means better responses with less noise         |
| **Scalability** | Complex features don't hit token limits                        |
| **Debugging**   | JSON files are human-readable for troubleshooting              |

---

## Multi-Repository Workspaces

Nightgauge supports coordinated development across multiple repositories:

```yaml
# .vscode/nightgauge-workspace.yaml
workspace:
  name: "MyApp"

repositories:
  - name: frontend
    path: ./packages/frontend
    role: primary
  - name: backend
    path: ./packages/backend
    role: primary

routing:
  patterns:
    "area:frontend": frontend
    "area:backend": backend
```

**Features:**

- Repository-scoped pipelines (each repo has isolated context)
- Label-based routing (auto-assign issues to correct repo)
- Repository switcher (status bar quick pick)
- Cross-repo epics (track features spanning multiple repos)

See [docs/MULTI_REPO_WORKSPACE.md](docs/MULTI_REPO_WORKSPACE.md) for complete
documentation.

---

## Configuration

Nightgauge uses a **6-tier configuration system** with layered precedence.
The most common configuration file is `.nightgauge/config.yaml`:

```yaml
# .nightgauge/config.yaml
project:
  # GitHub Project number (from URL: /orgs/your-org/projects/10)
  number: 10
  # Owner is inferred from repo, but can be overridden
  # owner: your-org

  # Enable automatic date field population
  auto_dates: true
```

| Setting              | Default | Description                                   |
| -------------------- | ------- | --------------------------------------------- |
| `project.number`     | —       | GitHub Project number for board sync          |
| `project.owner`      | repo    | Project owner (org or user)                   |
| `project.auto_dates` | false   | Enable automatic Start/Target date population |

### Configuration Tiers

| Tier | File/Source                     | Purpose               |
| ---- | ------------------------------- | --------------------- |
| 1    | Built-in defaults               | Sensible defaults     |
| 2    | `~/.nightgauge/config.yaml`     | User-wide preferences |
| 3    | `.nightgauge/config.yaml`       | Project/team settings |
| 4    | `.nightgauge/config.local.yaml` | Developer overrides   |
| 5    | `NIGHTGAUGE_*` environment vars | CI/CD overrides       |
| 6    | CLI flags                       | One-time overrides    |

See [docs/CONFIGURATION.md](docs/CONFIGURATION.md) for complete configuration
reference and [docs/MIGRATION.md](docs/MIGRATION.md) for migrating from the
legacy config file. See also [docs/DEPRECATIONS.md](docs/DEPRECATIONS.md).

---

## Repository Structure

```
nightgauge/
├── packages/                      # Products
│   ├── nightgauge/           # VSCode extension (primary UX)
│   └── nightgauge-sdk/              # Programmatic SDK
├── skills/                        # Pipeline instruction layer
│   ├── nightgauge-issue-pickup/     # Stage 1: Claim issue
│   ├── nightgauge-feature-planning/ # Stage 2: Design
│   ├── nightgauge-feature-dev/      # Stage 3: Implement
│   ├── nightgauge-feature-validate/ # Stage 4: Validate
│   ├── nightgauge-pr-create/        # Stage 5: Create PR
│   ├── nightgauge-pr-merge/         # Stage 6: Merge
│   ├── smart-setup/              # Utility: Make repos AI-ready
│   └── update-docs/              # Utility: Documentation sync
├── claude-plugins/                # Claude Code integration
│   └── nightgauge/                  # /nightgauge:* commands
├── standards/                     # Coding and security standards
└── docs/                          # Framework documentation
```

---

## Additional Skills

Beyond the core pipeline, Nightgauge includes utility skills:

| Skill            | Purpose                                               |
| ---------------- | ----------------------------------------------------- |
| **smart-setup**  | Make any repository AI-ready with AGENTS.md and docs/ |
| **update-docs**  | Verify documentation matches current codebase         |
| **pr-preflight** | Run pre-submission validation checks                  |
| **issue-create** | Create well-structured issues with proper labels      |
| **test-gen**     | Generate tests for existing code                      |
| **doc-gen**      | Generate documentation from code                      |

---

## Philosophy

Nightgauge is built on these principles:

- **Documentation-first** — Read docs before writing code
- **Plan before implement** — Design with user approval
- **Quality gates, not suggestions** — Enforce standards at each step
- **Context isolation** — Fresh subagents with JSON handoffs
- **Portable skills** — Works across all major AI coding tools

---

## Documentation

- **[Nightgauge Guide](docs/NIGHTGAUGE_SDLC.md)** — Complete adoption
  guide
- [Getting Started](docs/GETTING_STARTED.md) — Usage, verification and next
  steps after the Quick Start install
- [Adapter Selection Guide](docs/ADAPTER_GUIDE.md) — Choose, set up, and
  troubleshoot adapters
- [Architecture](docs/ARCHITECTURE.md) — System design and patterns
- [Configuration](docs/CONFIGURATION.md) — Full configuration reference
- [Multi-Repo Workspaces](docs/MULTI_REPO_WORKSPACE.md) — Multi-repository setup
- [Context Architecture](docs/CONTEXT_ARCHITECTURE.md) — Pipeline handoff
  schemas
- [Troubleshooting](docs/TROUBLESHOOTING.md) — Common issues and solutions

---

## Contributing

New contributors work from a **fork** — you do not need push access to the
canonical repo. See [CONTRIBUTING.md](CONTRIBUTING.md); start with the **Your
first contribution** fork workflow and **Prerequisites** at the top, then browse
[`good first issue`](https://github.com/nightgauge/nightgauge/issues?q=is%3Aissue+is%3Aopen+label%3A%22good+first+issue%22)
and
[`help wanted`](https://github.com/nightgauge/nightgauge/issues?q=is%3Aissue+is%3Aopen+label%3A%22help+wanted%22).

---

## Community and Support

- **Questions & getting started** →
  [GitHub Discussions](https://github.com/nightgauge/nightgauge/discussions)
- **Bugs & feature requests** →
  [open an issue](https://github.com/nightgauge/nightgauge/issues/new/choose)
- **Support policy & triage cadence** → [SUPPORT.md](SUPPORT.md)
- **Security vulnerabilities** → [SECURITY.md](SECURITY.md) (do not open a
  public issue)
- **Community expectations** → [Code of Conduct](CODE_OF_CONDUCT.md)

---

**Author:** nightgauge **License:** Apache-2.0
