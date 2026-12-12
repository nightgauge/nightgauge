# No-catalog CLI adapter evidence (#604)

This directory is the negative counterpart to
[`../grok-catalog/`](../grok-catalog/README.md): where that directory records
a **captured, real catalog command** to build a parser against, this one
records the **captured, real absence of one** for `codex`, `claude`, `gemini`,
and `copilot` — the evidence backing each adapter's
`adapterSpec.catalogSkipReason` in `internal/doctor/adapters.go`. Nothing here
is invented; every claim below is either a verbatim captured invocation or a
verified negative (binary not on `PATH`, package not installed).

| Field       | Value                             |
| ----------- | --------------------------------- |
| Host OS     | macOS 27.0 (Darwin 27.0.0, arm64) |
| Captured at | 2026-08-16                        |

No system `timeout(1)` was available on the capture machine (no GNU
coreutils), so every bounded invocation below used
`perl -e 'alarm 30; exec @ARGV' -- <cmd> <args>` with stdin redirected from
`/dev/null` — non-interactive and time-bounded, matching the discipline this
issue requires (never a bare interactive launch, never a command that could
block on a prompt).

## codex — no models/catalog command

| Field       | Value                                   |
| ----------- | --------------------------------------- |
| Command     | `codex --help`                          |
| CLI version | `codex-cli 0.145.0` (`codex --version`) |
| Exit code   | 0                                       |
| Captured to | `codex-help.txt` (verbatim)             |

`codex --help` lists 27 subcommands (`exec`, `review`, `login`, `mcp`,
`plugin`, `doctor`, `sandbox`, `debug`, …) and top-level flags including
`-m, --model <MODEL>` — which **selects** a model for the session, not one
that **lists** the catalog of available models. No subcommand or flag named
`models`, `list-models`, or similar appears anywhere in the captured output
(`grep -i models codex-help.txt` matches nothing — pinned by
`TestNoCatalogEvidence_CodexHelpHasNoModelsCommand`).

## claude — no models/catalog command

| Field       | Value                                        |
| ----------- | -------------------------------------------- |
| Command     | `claude --help`                              |
| CLI version | `2.1.233 (Claude Code)` (`claude --version`) |
| Exit code   | 0                                            |
| Captured to | `claude-help.txt` (verbatim)                 |

`claude --help` lists subcommands (`agents`, `auth`, `doctor`, `mcp`,
`plugin`, `project`, `update`, …) and top-level flags including
`--model <model>` and `--fallback-model <model>` — both **select** a model,
neither **lists** one. No subcommand or flag named `models`, `list-models`,
or similar appears anywhere in the captured output (`grep -i models
claude-help.txt` matches nothing — pinned by
`TestNoCatalogEvidence_ClaudeHelpHasNoModelsCommand`).

## gemini — no CLI installed to probe

`gemini` was not on `PATH` (`which gemini` → `gemini not found`) and no
global npm package provides it (`npm list -g --depth=0 | grep -i gemini` →
no match) on the capture machine. There is no genuine command/output shape
to build a parser against — capturing one would mean fabricating it, which
the fixture-realism rule forbids. No `--help` output is committed here
because none exists; the negative result itself is the evidence.

## copilot — no functioning standalone CLI to probe

The only `copilot` resolvable on the capture machine's `PATH` is a VS Code
Copilot Chat extension bootstrap shim
(`~/Library/Application Support/Code/User/globalStorage/github.copilot-chat/copilotCli/copilot`),
not a genuine standalone GitHub Copilot CLI install (no `@github/copilot` npm
package is installed globally either). Both `copilot --version` and
`copilot --help` produce the same output regardless of the flag given —
captured verbatim in `copilot-help.txt`:

```
Cannot find GitHub Copilot CLI (https://docs.github.com/en/copilot/how-tos/set-up/install-copilot-cli)
Install GitHub Copilot CLI? ['y/N']
```

Exit code 0 in both cases — with stdin redirected from `/dev/null` the shim's
own install prompt reads EOF and defaults to "N" rather than hanging, so the
invocation is non-interactive-safe, but it never reaches a real CLI to probe
a catalog command against.

## Revisiting this decision

Each `catalogSkipReason` string names the vendor whose release could close
this gap. When a future `codex`/`claude` release adds a models-listing
command, or a genuine `gemini`/`copilot` CLI becomes available to capture
against, wire it the same way `grok` was wired in #602: a real invocation,
committed verbatim, parsed by a dedicated `parse<Adapter>Catalog` function,
with drift tests built by mutating the captured fixture — never a shape
authored from memory.

## Login-check evidence (#3767)

`nightgauge doctor` raises NGD106 only for adapters with a free status
subcommand whose exit code tracks login state (`adapterSpec.authStatusArgs`,
#3758). The rows below back each `authStatusSkipReason` in
`internal/doctor/adapters.go`. Captured 2026-12-06 on macOS (Darwin 27.2.0,
arm64) with `perl -e 'alarm 20; exec @ARGV' -- <cmd>` and stdin from
`/dev/null`.

### gemini — no status subcommand

| Field       | Value                                                  |
| ----------- | ------------------------------------------------------ |
| Commands    | `gemini --help`, `gemini auth status`                  |
| CLI version | `0.72.0` (`@google/gemini-cli`, `gemini --version`)    |
| Exit codes  | 0, 41                                                  |
| Captured to | `gemini-help.txt`, `gemini-auth-status-logged-out.txt` |

The command list has `mcp`, `extensions`, `skills`, `hooks`, `gemma` and
`models`, and no `auth`, `login`, `status` or `whoami`. `gemini auth status`
is not a subcommand: the default `gemini [query..]` command takes it as a
prompt. Logged out it exits 41 asking for an auth method; logged in it would
send a model request, so it must never be used as a probe. Pinned by
`TestNoAuthStatusEvidence_GeminiHelpHasNoStatusCommand`.

### copilot — no status subcommand

| Field       | Value                                                        |
| ----------- | ------------------------------------------------------------ |
| Commands    | `copilot --help`, `copilot auth status`                      |
| CLI version | `GitHub Copilot CLI 1.0.121.` (`@github/copilot`)            |
| Exit codes  | 0, 1                                                         |
| Captured to | `copilot-cli-help.txt`, `copilot-auth-status-logged-out.txt` |

The command list has `login` and no `logout`, `auth`, `status` or `whoami`.
`copilot auth status` exits 1 with `error: Invalid command format.`
`copilot-help.txt` above is the VS Code shim capture behind the catalog
decision; `copilot-cli-help.txt` is the real CLI. Pinned by
`TestNoAuthStatusEvidence_CopilotHelpHasNoStatusCommand`.

### Re-verified 2026-12-12 (#3923)

Both CLIs were re-captured with the same harness (`alarm 30`). Neither release
adds a status subcommand, so both skip reasons and every committed fixture
stay unchanged.

| CLI     | Version (`--version`)         | `--help` | `auth status` |
| ------- | ----------------------------- | -------- | ------------- |
| gemini  | `0.73.0`                      | exit 0   | exit 41       |
| copilot | `GitHub Copilot CLI 1.0.125.` | exit 0   | exit 1        |

`gemini --help` and `gemini auth status` output is byte-identical to
`gemini-help.txt` and `gemini-auth-status-logged-out.txt`. `copilot auth
status` output is byte-identical to `copilot-auth-status-logged-out.txt`.
`copilot --help` differs from `copilot-cli-help.txt` only in flag
descriptions and examples; its command list is unchanged, with `login` and no
`logout`, `auth`, `status` or `whoami`.

Both CLIs were installed with `npm install --prefix <tmp>` (never `-g`) and
run with `HOME` set to an empty temporary directory and `GEMINI_API_KEY`,
`GOOGLE_API_KEY`, `GOOGLE_GENAI_USE_VERTEXAI`, `GOOGLE_APPLICATION_CREDENTIALS`,
`GH_TOKEN`, `GITHUB_TOKEN` and `COPILOT_GITHUB_TOKEN` unset, so every capture
is logged out. Temporary paths are redacted to `<tmp-home>`.

### grok — no status subcommand

| Field       | Value                                 |
| ----------- | ------------------------------------- |
| Command     | `grok help`                           |
| CLI version | `grok 1.0.88 (2fe3608f7398) [stable]` |
| Exit code   | 0                                     |
| Captured to | `grok-help.txt` (verbatim)            |

The command list has `login` and `logout` and no `status` or `whoami`.
`grok auth status` exits 2 with `error: unrecognized subcommand 'status'`.
`grok usage` makes a network call; it was not adopted because no logged-out
capture shows its exit code tracks login state. Pinned by
`TestNoAuthStatusEvidence_GrokHelpHasNoStatusCommand`.

### opencode — `auth list` is not a status check

| Field       | Value                                                              |
| ----------- | ------------------------------------------------------------------ |
| Commands    | `opencode auth --help`, `opencode auth list`                       |
| CLI version | `opencode v2.4.2`                                                  |
| Exit codes  | 0, 0                                                               |
| Captured to | `opencode-auth-help.txt`, `opencode-auth-list-no-integrations.txt` |

`opencode auth` offers `list, login, logout, export, import, switch`, no
status. With nothing stored, `opencode auth list` prints `No authenticated
integrations` and exits 0, which breaks the `authStatusArgs` contract (exit 0
means logged in). opencode also authenticates providers from environment
variables that `auth list` does not report, so a text match would raise a
false NGD106. Pinned by
`TestNoAuthStatusEvidence_OpenCodeAuthListIsNotAStatusCheck`.

Revisit each row when a vendor release adds a status subcommand: capture it
logged in and logged out, commit both verbatim, then set `authStatusArgs`.
