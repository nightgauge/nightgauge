# Hook Contract

This document defines the contract for deterministic operations in the
Nightgauge pipeline. These operations are now implemented directly in the
`nightgauge` Go binary — there are no intermediate shell script wrappers.

## Migration complete

Shell scripts that previously lived in
`claude-plugins/nightgauge/hooks/lib/` have been removed. The directory is
now empty. Skills invoke the `nightgauge` Go binary directly.

## Binary resolution

Hooks and skills resolve the binary in this order: `$NIGHTGAUGE_BIN`, `PATH`,
the recorded VS Code extension bundle (hooks only), then `~/go/bin`. The cascade
lives in `claude-plugins/nightgauge/hooks/lib/guard.sh` and
`skills/_shared/PREFLIGHT.md`.

A repository's `bin/nightgauge` runs only with `NIGHTGAUGE_DEV_REPO_BIN=1` in a
verified core checkout, ahead of the bundle. A verified checkout has the exact
module line in `go.mod` and an exact `github.com/nightgauge/nightgauge` origin.
The setting is environment-only, since repository config could otherwise enable
its own gate. Forks use `NIGHTGAUGE_BIN=$PWD/bin/nightgauge`.

If the binary is missing, the pipeline exits immediately with an actionable
error message and build instructions.

## The PreToolUse gate

One hook, `pre-tool-use.sh`, runs before every Bash, Edit and Write call. It
starts one process of the binary, `nightgauge hook pre-tool-use`, which makes
every check in order: the workflow gate, then for Bash the careful gate, the
stage gate and the check on how the full local gate is started. The first denial
wins.

It runs before every tool call, so it stays cheap. It resolves no GitHub token,
because no check calls GitHub, and it reads configuration only for a command that
a configurable rule covers. Four separate hooks with a token lookup each cost six
times the CPU, and on an overloaded machine they ran past their time limits.

**A gate that cannot run blocks the call.** Claude Code runs the tool call after
any hook failure other than exit 2, so each case is handled explicitly:

| What happened                       | Result                                                      |
| ----------------------------------- | ----------------------------------------------------------- |
| The hook reached its limit (60 s)   | Blocked by `"onFailure": "block"` in `hooks.json`           |
| The script is missing or crashed    | Blocked by `"onFailure": "block"` in `hooks.json`           |
| The binary failed                   | Blocked: the wrapper exits 2                                |
| The binary is older than the plugin | Denied in an opted-in repository, skipped elsewhere         |
| No binary resolves                  | Denied in an opted-in repository, skipped elsewhere (#2765) |
| The payload does not parse          | Allowed: there is no command to check                       |

A blocked call names the reason, and Claude can try it again. `onFailure` needs
Claude Code 2.1.295; an older version ignores it, so a timeout there still lets
the call through. `prompt-sanitize.sh` is a gate too and blocks in the same way.
Every other hook is an observer and never blocks.

The binary and the plugin update separately. After a plugin update, update or
rebuild the binary too: a binary without `hook pre-tool-use` cannot make the
checks, and the session start shows a warning.

## Build the binary

```bash
go build -o bin/nightgauge ./cmd/nightgauge/
```

See [docs/GO_BINARY.md](GO_BINARY.md) for full Go binary documentation.

## Required commands (missing binary = pipeline aborts)

| Command                            | Purpose                                                        | Invoked by               | Arguments                                                 | Output format    |
| ---------------------------------- | -------------------------------------------------------------- | ------------------------ | --------------------------------------------------------- | ---------------- |
| `nightgauge ci wait`               | Poll GitHub CI checks for a PR until terminal state            | `CI_GATE.md`             | `<pr-number> [--timeout <seconds>] [--json]`              | JSON (see below) |
| `nightgauge hook check-deps`       | Report an issue's open dependencies (native and body-declared) | `DEPENDENCY_CHECKING.md` | `<issue-number> [--check-only] [--json]`                  | JSON (see below) |
| `nightgauge epic check-completion` | Detect whether all sub-issues of an epic are complete          | `EPIC_HANDLING.md`       | `<issue-number> [--sweep] [--check-only] [--json]`        | JSON (see below) |
| `nightgauge pr create`             | Create the epic branch → main PR when all sub-issues land      | `EPIC_HANDLING.md`       | `--title <t> --head <b> --base <b> [--body <b>] [--json]` | JSON (see below) |
| `nightgauge project move-status`   | Transition issue board status (in-progress, in-review, done)   | all pipeline skills      | `<issue-number> <status> [--json]`                        | JSON (see below) |

### `nightgauge ci wait`

**Exit codes:**

| Code | Meaning                                |
| ---- | -------------------------------------- |
| 0    | All CI checks passed                   |
| 1    | One or more CI checks failed           |
| 2    | Timeout reached before terminal state  |
| 3    | Error (invalid args, binary not found) |

**Output JSON schema:**

```json
{
  "all_passed": true,
  "has_checks": true,
  "failed_count": 0,
  "pending_count": 0,
  "failures": [{ "name": "string", "conclusion": "string" }]
}
```

**Progress lines** (written to stdout during polling, for skillRunner):

```
CI_PROGRESS:{"state":"PENDING","elapsed":30,"pending":2,"completed":1}
```

### `nightgauge hook check-deps`

With an issue number, reports the issue's **open dependencies**: its native
`blockedBy` relationships and the dependencies its body declares
(`Depends on: #N`, `Blocked by <repo> #N`, entries under a `## Dependencies`
section), resolved against the workspace's repositories. Rules:
[AUTONOMOUS_ORCHESTRATOR.md § Body Text](AUTONOMOUS_ORCHESTRATOR.md#body-text-same-repo-and-cross-repo).

**Exit codes:**

| Code | Meaning                                                                                 |
| ---- | --------------------------------------------------------------------------------------- |
| 0    | Evaluated (with `--check-only`: no open dependencies)                                   |
| 1    | `--check-only` and the issue has open dependencies (JSON printed), or evaluation failed |
| 3    | Error (binary not found or build failed)                                                |

**Output JSON schema:**

```json
{
  "issue_number": 42,
  "has_open_dependencies": true,
  "should_block": true,
  "open_dependencies": [
    { "number": 41, "title": "...", "state": "OPEN", "repo": "owner/repo", "source": "blockedBy" },
    {
      "number": 12,
      "title": "...",
      "state": "OPEN",
      "repo": "owner/widget-api",
      "source": "body",
      "source_line": "Blocked by widget-api #12"
    }
  ],
  "open_count": 2
}
```

Without an issue number it reports whether the required host tools are
available (`ok`, `required`, `optional`, `missing`).

### `nightgauge epic check-completion`

**Arguments:**

- `<issue-number>` — Issue number to check (sub-issue or epic)
- `--sweep` — Optional flag; check all epics in the repository
- `--check-only` — Optional flag; returns status without auto-closing
- `--json` — Output JSON

**Exit codes:**

| Code | Meaning |
| ---- | ------- |
| 0    | Success |
| 1    | Error   |

**Output JSON schema (default mode, returns array):**

```json
[
  {
    "epicNumber": 42,
    "title": "Epic title",
    "complete": true,
    "total": 5,
    "closed": 5,
    "open": 0
  }
]
```

**Output JSON schema (`--check-only` mode):**

```json
[
  {
    "action": "ready-to-close",
    "epic_number": 42,
    "epic_title": "Epic title"
  }
]
```

`action` values: `"ready-to-close"` | `"not-ready"` | `"no-parent"`

### `nightgauge pr create`

**Exit codes:**

| Code | Meaning                                 |
| ---- | --------------------------------------- |
| 0    | Success (PR created or already existed) |
| 1    | Error                                   |

**Output JSON schema:**

```json
{
  "action": "created",
  "pr_url": "#123"
}
```

`action` values: `"created"` | `"already-exists"` | `"failed"`

### `nightgauge project move-status`

**Purpose:** Transitions the GitHub Project board status for an issue.

**Arguments:**

- `<issue-number>` — Issue number
- `<status>` — One of `ready`, `in-progress`, `in-review`, `done`, `blocked`,
  `needs-info`
- `--json` — Output JSON

It shares one status-write path with `project sync-status` (#3965): the board
is resolved from config, and after the write it runs the default branch's
status-change automation trigger (see
[AUTOMATIONS.md](AUTOMATIONS.md#how-triggers-work)). Trigger output goes to
stderr; a trigger failure is a warning and the verb still exits 0.

**Output JSON schema:**

```json
{
  "issueNumber": 42,
  "status": "in-review",
  "result": "moved",
  "projectNumber": 7,
  "automation": "ok"
}
```

`automation` values: `"ok"` | `"failed"` | `"skipped"`

**Exit codes:**

| Code | Meaning                                  |
| ---- | ---------------------------------------- |
| 0    | Success                                  |
| 1    | Error (invalid status, API failure, I/O) |

### `nightgauge pre-push validate`

**Purpose:** Runs pre-push merge validation gate against the merged state
(feature + target). Validates build, test, vet, security, and static checks.

**Arguments:**

- `<issue-number>` — Issue number (positional, required)
- `--target` (default: `main`) — Target branch to merge against
- `--timeout` (default: `hooks.pre_push.timeout_seconds`, else `1800`) — Limit
  in seconds; `go test -timeout` gets what remains of it less 60 s, so a hung
  package normally panics with its goroutine dump first; `0` means no limit
- `--json` — Output JSON instead of human-readable

**Exit codes:**

| Code | Meaning                                      |
| ---- | -------------------------------------------- |
| 0    | All validation phases passed                 |
| 1    | One or more phases failed (see context file) |
| 3    | A limit expired; no check failed             |

On a timeout the phase in progress reports `timeout`, `failure_kind` is
`timeout`, the context file's `overall_status` is `timeout`, and the reason names
the phase, the limit and how to raise it. `--json` uses the same exit codes.

Only the Go `test` phase can be skipped, and `go build` and `go vet` still run. It
reports `skipped` with `test_skip_reason` only when
`.ci-local-logs/go-test-pass.tree` matches the merged tree. A non-Go change gets no
skip of its own, because Go tests read `skills/`, `docs/` and `scripts/`. Any doubt
runs the suite. CI still runs it on the pull request.

**Output JSON schema:**

```json
{
  "decision": "allow",
  "issue_number": 2609,
  "target_branch": "main",
  "feature_branch": "feat/2609-...",
  "validation_phases": {
    "merged_state": "passed",
    "build": "passed",
    "test": "passed",
    "vet": "passed",
    "security": "passed",
    "static_checks": "passed"
  },
  "critical_findings": 0,
  "context_path": "/path/to/repo/.git/nightgauge/pipeline/pre-push-2609.json",
  "started_at": "2026-04-08T00:00:00Z",
  "completed_at": "2026-04-08T00:01:30Z"
}
```

### `nightgauge pre-push install`

**Purpose:** Installs a git pre-push hook into `.git/hooks/pre-push` that calls
`nightgauge pre-push validate` before each push from a pipeline branch.

The hook is not carried in the binary (#3383): the command copies the
`git-hooks/pre-push` file that ships beside it in the release archive and the
VSIX, found in the order `docs/RELEASE_BINARIES.md` documents. A binary built
with `go install` has nothing beside it; set `NIGHTGAUGE_SHIPPED_FILES_DIR` to
a nightgauge checkout before running the command.

**Exit codes:**

| Code | Meaning                                                                                                                              |
| ---- | ------------------------------------------------------------------------------------------------------------------------------------ |
| 0    | Hook installed                                                                                                                       |
| 1    | Error (I/O, path); the shipped hook not found (the error lists every path tried); or the shipped hook's sha256 is not the pinned one |

## Optional commands (failure = logged warning, execution continues)

| Command                          | Purpose                                          | Invoked by        | When used                                |
| -------------------------------- | ------------------------------------------------ | ----------------- | ---------------------------------------- |
| `nightgauge project sync-status` | Sync the project board Status field for an issue | multiple skills   | After every significant state transition |
| `nightgauge issue close`         | Close issues and sync board status to Done       | pr-merge SKILL.md | After every PR merge                     |

### `nightgauge project sync-status`

When the command fails (e.g., board access is unavailable), a warning is logged
and execution continues. Board sync is informational and does not gate pipeline
progress.

### `nightgauge issue close`

Handles:

- Closing the merged issue via GitHub API
- Syncing the project board Status field to "Done" (does not rely on GitHub's
  built-in project automations, which are unreliable)
- In batch mode: closing all batch issues

When the command fails, the pr-merge skill logs a warning — board status may be
left in "In Progress", but the pipeline completes.

## What happens when the binary is missing

| Classification | Command missing                    | Behavior                                                  |
| -------------- | ---------------------------------- | --------------------------------------------------------- |
| **Required**   | `nightgauge ci wait`               | Pipeline exits with `exit 1` and actionable error message |
| **Required**   | `nightgauge hook check-deps`       | Pipeline exits with `exit 1` and actionable error message |
| **Required**   | `nightgauge epic check-completion` | Pipeline exits with `exit 1` and actionable error message |
| **Required**   | `nightgauge pr create`             | Pipeline exits with `exit 1` and actionable error message |
| **Required**   | `nightgauge project move-status`   | Pipeline exits with `exit 1` and actionable error message |
| **Optional**   | `nightgauge project sync-status`   | Warning logged to stderr; board sync skipped              |
| **Optional**   | `nightgauge issue close`           | Warning logged to stderr; issue closure skipped           |

**Error message format** (required commands):

```
ERROR: nightgauge binary not found.
This binary is required for [PURPOSE]. Build it first:
  go build -o bin/nightgauge ./cmd/nightgauge/
```

**Warning message format** (optional commands):

```
WARNING: nightgauge project sync-status failed. Board sync will be skipped.
```

## Go binary dependency

All pipeline operations depend on the `nightgauge` Go binary. Skills resolve it
as described in [Binary resolution](#binary-resolution). If that finds nothing,
they exit with code 1 and print install instructions.

Build the binary:

```bash
go build -o bin/nightgauge ./cmd/nightgauge/
```

See [docs/GO_BINARY.md](GO_BINARY.md) for full Go binary documentation.
