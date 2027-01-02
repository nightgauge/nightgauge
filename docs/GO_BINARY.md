# Go Binary Architecture

The `nightgauge` CLI is a compiled Go binary that serves as the
deterministic layer of the pipeline. It replaces all shell scripts and external
CLI dependencies (gh, jq, bash 4.x) with a single, zero-dependency binary.

## Installation

Choose the installation method based on your context:

| Context                  | Recommended Method | Command                                                                                                             |
| ------------------------ | ------------------ | ------------------------------------------------------------------------------------------------------------------- |
| Solo developer (macOS)   | Homebrew           | `brew install --cask nightgauge/tap/nightgauge`                                                                     |
| Team / CI (macOS, Linux) | GitHub Releases    | Download the tarball + SHA256 checksum from the [latest release](https://github.com/nightgauge/nightgauge/releases) |
| Go developer             | go install         | `go install github.com/nightgauge/nightgauge/cmd/nightgauge@latest`                                                 |
| VSCode Extension user    | Bundled in VSIX    | Automatic — installed via extension                                                                                 |

The binary is built and tested for macOS (arm64/amd64) and Linux (amd64).
Windows is not currently supported — use WSL2.

### Homebrew (macOS)

```bash
brew tap nightgauge/tap
brew install --cask nightgauge/tap/nightgauge
```

Each release proposes the new cask as a pull request on the tap (GoReleaser),
and `brew` serves it once that pull request is merged. The daily release
watchdog fails and opens an issue while the tap is behind the latest release.
Supports both Apple Silicon (arm64) and Intel (amd64) Macs.

### go install

```bash
go install github.com/nightgauge/nightgauge/cmd/nightgauge@latest
```

Requires Go 1.27+. The binary is installed to `$GOPATH/bin/nightgauge`.

### npm postinstall (SDK — in-repo builds only)

> The SDK is **not published to npm**. This postinstall path applies when you
> install dependencies inside a clone of this repository (`npm install` at the
> repo root); it is not an installation method for the binary on its own.

When the SDK package's dependencies are installed, the postinstall script
automatically downloads the matching binary for your platform. No manual
steps required.

The postinstall script:

- Downloads the correct binary from the GitHub Release matching the SDK version
- Verifies SHA256 checksum against `manifest.json`
- Falls back to `go build` if Go is present and download fails
- Never fails `npm install` — warns on failure and exits 0

Set `NIGHTGAUGE_SKIP_POSTINSTALL=1` to skip binary download.

## Why Go

- **Performance**: Single binary, zero cold start, no runtime dependencies
- **IP Protection**: Compiled binary protects orchestration logic
- **Cross-Platform**: Compiles natively for macOS and Linux (Windows
  cross-compiles but is untested/unsupported — use WSL2)
- **Quality**: Static typing, compile-time guarantees, built-in race detector

## Building

```bash
go build -o bin/nightgauge ./cmd/nightgauge/
```

Cross-compile for releases:

```bash
GOOS=darwin GOARCH=arm64 go build -o bin/nightgauge-darwin-arm64 ./cmd/nightgauge/
GOOS=darwin GOARCH=amd64 go build -o bin/nightgauge-darwin-amd64 ./cmd/nightgauge/
GOOS=linux GOARCH=amd64 go build -o bin/nightgauge-linux-amd64 ./cmd/nightgauge/
```

## Testing

```bash
go test ./...                        # All tests
go test ./internal/hooks/            # Hook tests only
go test ./internal/validation/       # Validation tests
go test ./internal/intelligence/...  # Intelligence tests
```

## Package Structure

```text
cmd/nightgauge/          Entry point (Cobra CLI)
internal/
├── github/                   GitHub GraphQL client
│   ├── client.go            Authentication, query execution
│   ├── board.go             Project board operations
│   ├── issues.go            Issue/PR operations
│   ├── labels.go            Repository label CRUD (GraphQL)
│   └── views.go             Project board view operations (GraphQL list, REST create)
├── hooks/                    Claude Code hook implementations
│   ├── gate.go              PreToolUse workflow gate (parses git argv, not substrings)
│   ├── cmdparse.go          Shell-command tokenizer for the guards (#4069)
│   ├── stop.go              Stop verification (PLAN.md)
│   ├── format.go            Format-on-save dispatcher
│   ├── context.go           Session context injection
│   ├── notify.go            Desktop notifications
│   ├── deps.go              Dependency checking
│   └── sanitize.go          Prompt injection detection
├── intelligence/             Pipeline intelligence
│   ├── complexity/          Issue complexity estimation
│   ├── routing/             Model routing decisions
│   ├── tokens/              Token budget and cost estimation
│   ├── learning/            Self-improvement tuning
│   ├── suggestions/         Health-based suggestions
│   ├── failure/             Failure classification
│   └── teams/               Agent team waves, deps, budget
├── ipc/                      IPC server for VSCode
│   └── server.go            JSON-over-stdio protocol
├── orchestrator/             Pipeline scheduling
│   └── scheduler.go         Issue picking and execution
├── platform/                 Platform API client
│   └── client.go            REST client with health polling
├── trace/                    Per-run lifecycle decision trace (ADR 013)
│   ├── events.go            Envelope + kind taxonomy + typed payloads
│   ├── store.go             Per-run JSONL writer/readers (fail-open)
│   └── export.go            Trace + RunRecord + exit-record join
└── validation/               Migration validation
    └── runner.go             Parallel shell/Go comparison
```

## Authentication

The `nightgauge` CLI requires a GitHub token for API operations.

**Auto-detection** (preferred): The binary reads `GITHUB_TOKEN` environment
variable, falling back to `gh auth token` output if available.

**Manual**: Set `GITHUB_TOKEN` environment variable:

```bash
export GITHUB_TOKEN=$(gh auth token)
```

### Platform license key

The CLI and the daemon (`serve`, `pipeline backfill`) resolve the platform
license key once, in `internal/keychain`, highest precedence first:

1. the `NIGHTGAUGE_LICENSE_KEY` environment variable (source `env`);
2. the OS keychain entry (source `keychain`);
3. `platform.license_key` in the machine-tier config file (source
   `machine-file`).

`serve` consults the stored key (2 and 3) only when `platform.enabled: true`;
the environment variable opts in on its own. There is no `--license-key` flag:
a flag puts the key on argv, where other local users can read it through `ps`.

The keychain entry contract is fixed; the VS Code extension depends on it:

| Field   | Value                                                              |
| ------- | ------------------------------------------------------------------ |
| Service | `nightgauge`                                                       |
| Account | `platform.license_key` (the same string as the config path)        |
| Store   | macOS Keychain, Windows Credential Manager, Secret Service (Linux) |

Manage it with `nightgauge auth license`:

```bash
printf '%s' "$KEY" | nightgauge auth license set   # key on stdin, never argv
nightgauge auth license status                     # source and fingerprint, never the key
nightgauge auth license clear                      # every stored copy; non-zero if an entry may remain
```

Each subcommand takes `--json`. The field names are a contract with the VS
Code extension, pinned on both sides by
`cmd/nightgauge/testdata/auth-license-contract.json`. The `fingerprint` field
is the first 12 hex characters of
`scrypt(key, "nightgauge/license-fingerprint/v1", N=32768, r=8, p=1, 32 bytes)`.
It identifies a key without revealing it, and the slow KDF makes an offline
guess against a printed or stored fingerprint expensive whatever the key's
entropy. Changing the salt or any parameter changes every fingerprint; the
extension versions its stored sync record with the scheme, so a record from
an older scheme is ignored rather than read as a rotation.

- `set` removes any plaintext copy from the machine-tier file once the
  keychain holds the key, so rotating the key never leaves the old one on
  disk.
- `clear` removes the keychain entry, the machine-tier copy and a copy in the
  workspace's `.nightgauge/config.local.yaml`, and reports a copy in the
  committed `.nightgauge/config.yaml` (which it does not edit). It exits
  non-zero only when a keychain entry may remain (a timeout or an unexpected
  keychain error). A host with no keychain service at all (no backend, no
  D-Bus session, no Secret Service) is where `set` uses the file, so there
  `clear` succeeds once the file copy is gone and reports `noKeychain`.

On a host with no keychain service — a headless Linux runner without a
Secret Service, a container, an SSH session whose login keychain refuses
interaction — `set` says so and writes the machine-tier file instead,
atomically, with mode `0600`, and refuses a symlinked file. Each keychain call
is bounded (3 s). A read that times out falls back to the file. A write that
times out is an error and is not written to the file, because the abandoned
write can still complete (for example after an unlock prompt is answered) and
the key would then exist in two places. `status` reports the keychain as
unavailable and why. The environment variable works everywhere.

**Model-provider API keys** use `nightgauge auth provider set|status|clear
<provider>` instead: account `provider.<name>.api_key`, environment first,
then the keychain, and no machine-tier file fallback. With no keychain, `set`
fails and the provider's environment variable is the only source. See
[CONFIGURATION.md](CONFIGURATION.md#model-provider-api-keys-nightgauge-auth-provider).

**Threat model** (ADR-024 § 5). The keychain protects the key from other OS
users, from backups and sync of plain files, and from commits; it does not
isolate it from other programs running as you. Any process running as the same
user can read the item without a prompt (on macOS through `/usr/bin/security`,
which created it), and **pipeline agents are same-user processes**, so an agent
can read it too. That is the same exposure as `gh`'s token or a `0600` file.
Credentials an agent can reach are therefore scoped to what an agent may do:
the license key is per device and revocable, and the GitHub token should be the
least-privileged token that runs the pipeline.

**CI hosts.** A CI host is one whose `CI` variable is `true` (in any case) or
`1`. There Nightgauge never writes a credential to disk: `auth license set` and
`forge auth login` / `refresh` refuse, writing neither the keychain nor the
machine-tier file, because a self-hosted runner shared between jobs would carry
one job's key into the next. Credentials resolve from the environment first:
`NIGHTGAUGE_LICENSE_KEY`; for GitHub, `GITHUB_TOKEN`, then `GH_TOKEN`, ahead of
every stored token with no exception. `github_user` is ignored in CI, because
the committed repository tier can set it and it would otherwise let a pull
request pick any identity gh has stored on a shared runner. `nightgauge doctor`
reports a credential found in the machine-tier file on a CI host (check
`ci_machine_credentials`).

The platform API key is read from `NIGHTGAUGE_API_KEY` and the license key
from `NIGHTGAUGE_LICENSE_KEY` (or the stores above). `serve` has no `--api-key`
or `--license-key` flag, and `forge auth login` reads its token from stdin
only: a flag puts the credential on argv, where other local users can read it
through `ps`.

#### The VS Code extension and the single source of truth

The extension keeps a copy in VS Code SecretStorage, because its own runtime
needs the value and the CLI never prints it. It writes the shared entry
through the same command: activating a license, starting a trial, saving a
key in Settings and the startup migration all pipe the key to
`nightgauge auth license set --json` on stdin (never argv or environment).
Clearing the key in Settings runs `auth license clear --json`. A binary that
predates `auth license` is reported as needing an update.

The extension does not hand the key to the daemon it starts (#2398). That
daemon reads the shared entry like any other, so the key is a stored
credential, which `serve` uses only when `platform.enabled: true`. A
`NIGHTGAUGE_LICENSE_KEY` in the environment VS Code was started from reaches
the daemon unchanged and stays an explicit opt-in.

**A signed-in machine gets a key without a paste (#1883).** After any platform
sign-in and on session restore, the extension walks a precedence ladder:
`NIGHTGAUGE_LICENSE_KEY`, then what `auth license status` reports (the OS
keychain or `platform.license_key` in the machine config), then SecretStorage.
Only when none resolves does it call `platform.requestDeviceKey`
(`POST /v1/license/device-key`, session JWT only), at most once per session,
because a second call for the same machine revokes that machine's previous
device key. The issued key is written like any other (SecretStorage and
`auth license set`), and the extension then calls `platform.reloadLicense`:
the running daemon re-resolves the stored key with `serve`'s own precedence,
adopts it only when it holds none, logs
`serve: platform license reloaded (license=present, ...)`, and attaches the
Action Center bridge. An explicit key is never replaced.

**The shared keychain entry is the source of truth.** The extension records
the fingerprint of the last key the CLI confirmed and compares fingerprints
on startup and after every write:

- same fingerprint: in sync;
- the CLI has no key: the extension's key is written;
- the CLI still holds the last confirmed key: the extension's newer key never
  reached it (a failed write), so it is written again;
- no usable fingerprint (an older binary, a failed or unparseable status):
  the extension keeps its key and asks for a newer binary;
- the keys differ but no sync was ever recorded: both are kept and the user
  is asked to activate one key;
- otherwise the key was changed outside VS Code, for example rotated with
  `auth license set` in a terminal. The CLI's key wins. The extension drops
  its stale copy and tells the user to run **Nightgauge: Activate License**
  with the current key. This is the only case in which the extension deletes
  its copy: it needs positive evidence, a well-formed fingerprint that
  differs from the one recorded at the last confirmed sync.

The CLI's key wins because it is the key a person changed deliberately and
the one every other process uses. The extension cannot read it (the CLI never
prints the key), so it must not keep handing its own. The daemon spawn waits
for this reconciliation, bounded at 5 s, so the daemon is never given a
stale `NIGHTGAUGE_LICENSE_KEY`.

The extension removes `platform.license_key` from the machine-tier file only
after the keychain write succeeded. When the write fails, the SecretStorage
copy stays and one warning names the command to run by hand. When the key
could only go to the plaintext file, one information message says so.

On macOS the stored value carries go-keyring's `go-keyring-base64:` prefix, so
read it through `nightgauge auth license status`, not by decoding `security`
output.

### The daemon's platform agent

When a platform and a license key are configured, `nightgauge serve`
(at startup, or later when `platform.reloadLicense` adopts a device key, #1883;
the Action Center bridge attaches at most once per daemon)
registers its own platform agent (`POST /v1/agents/register`,
`internal/platform/agent_registration.go`), heartbeats it and opens that
agent's command stream. The VS Code extension registers a second agent for
the same workspace, and the two declare the same workspace (#2335):

- `repos`: each member repository as its own `.nightgauge/config.yaml` names
  it (a `github:` block, otherwise top-level `owner` and `repo`). The members
  are the `.vscode/nightgauge-workspace.yaml` repositories, or the workspace
  root alone when there is no valid manifest. When no member is named, the
  effective `autonomous.enabled_repos` is used. `internal/agentworkspace`
  resolves the set.
- The workspace root is the one the extension uses. The extension starts the
  daemon with its window's folders in `NIGHTGAUGE_WINDOW_FOLDERS` (a JSON
  array, window order), because `--workspace` is the first folder that has a
  project config and can be another folder. The root is then the first
  folder's git root, as `git.root` answers it, or the folder itself; a
  multi-root window with no manifest whose every folder has a project config
  declares every folder. Without the variable (`nightgauge serve` from a
  terminal) the root is `--workspace`.
- `workspace`: `{slug, display_name}` when the manifest sets
  `workspace.name`. The slug is derived exactly as the extension derives it.

A part outside the service's bounds is dropped and logged rather than
costing the registration, and an account that belongs to no team is
registered again without the `workspace` block.

The registration and every heartbeat carry the agent's capability list
(#1569): `attention_resolve`, and `conversation` while the workspace's adapter
can host a conversation turn, so the capability follows an adapter switch
within one beat. They also carry `instance_id` (#2395), top-level
beside `execution_profile`: a random UUID v4 the daemon makes once per process
and keeps in memory only. Each editor window sends its own (one per
activation), on its registration, every heartbeat, and its deregistration
(`DELETE /v1/agents/{id}?instance_id=`). Every client of an agent advertises
its own execution profile onto it, and the instance id is how the service
keeps one record per client, so one window whose profile changed reads
differently from two windows that disagree. A service that predates the field
ignores it.

The registration also carries `workspace_key` (#1421): the key of the
workspace root the daemon serves, against whose scheduler and repositories it
executes relayed resolves. Each daemon reads its own workspace's
`STATE/attention/<workspace-key>` store (#3453); this key scopes the command
stream. The service keys the agent row on the machine id and this key, so one machine running daemons for two workspaces registers
two agents with two command streams, and a resolve of a card raised in one
workspace reaches that workspace's daemon and no other (ADR-019). The key is
the HMAC-SHA256 of the root in canonical form (absolute, symlinks resolved,
cleaned), keyed by the machine id, in hex: never the path. It is computed once
when the daemon starts, so a re-registration after an eviction carries the
same key and revives the same agent. A daemon with no root sends no key and
registers on the machine's own agent, as every daemon did before; so does a
service that predates the field, which ignores it.

A daemon the extension spawned carries the window's instance id instead of
making one (#2418): the extension hands it over in
`NIGHTGAUGE_AGENT_INSTANCE_ID`, and the daemon adopts it when it is within the
service's bound (1–64 of `[A-Za-z0-9_-]`), else makes its own. The window's
extension and its daemon register on two agent rows, the extension's keyed on
its machine id and the daemon's on its machine id and workspace key, and
each advertises the window's execution profile on its own 30-second beat; with
one instance id on both rows the service can count the window once instead of
reading the two rows as a conflict until both have beaten after a profile
switch.

Creating the named workspace, updating its agent or display name, and
linking the declared repositories need the owner or admin role on the
workspace's team. For a developer or viewer the service skips those writes,
registers the agent all the same, and lists each skipped write in the reply's
`refused_workspace_writes` (#2372). The daemon logs one line per refusal on
every registration, naming the workspace and the permission the write needs
(`workspace:create` or `workspace:update`); `platform.status` reports the
latest registration's refusals as `refusedWorkspaceWrites`; and the daemon
sends the extension a `platform.workspaceWritesRefused` event, which the
window shows as a warning, once for each set of refusals it has not shown
yet (it also reads `platform.status` whenever it connects, for a
registration it missed). The window's own registration reply carries the
same list, and the window shows it through the same once-per-set warning;
its workspace sync status then reads failed, with the refusals as the
reason, rather than synced, and the window registers again on its next
activation instead of reusing that registration. Every field the daemon or
the window logs or shows is cut to a bounded form with only graphic
characters, so no line break, line separator or bidirectional override in
the reply reaches a log line, and square brackets show as parentheses, since
the warning renders markdown link syntax as a link; the platform's own
message is never reported. Until someone with that role
registers the workspace, the declared repositories stay unlinked from it and
a remote trigger for one is refused.

The service places a trigger or a run verb on any agent that declares the
run's repository, so the daemon's stream can receive one. The daemon executes
`attention_resolve` itself, answers the two conversation turn command
types itself, never relaying either (see
[CONVERSATION_TURNS.md](CONVERSATION_TURNS.md), #1569), and adds a `queue_add`
to its own queue (below, #2440). It relays every other
command to the extension over the `agent.command` IPC event, `{agentId, frame}`, and the
extension carries it out and acknowledges it under `agentId`, the agent the
platform addressed. The extension says it is
attached with the `agent.attachExecutor` IPC method, on the daemon's stdio
transport only, each time it connects; until then a conversation turn
dispatches no run to this host (#1894,
[CONVERSATION_TURNS.md § Dispatching a run](CONVERSATION_TURNS.md#dispatching-a-run)).

A daemon with no extension attached executes a `trigger` itself (#3586). It
refuses the trigger, acking it `rejected` with a reason, when the payload lacks
an owner, repo or issue number (`invalid-command`); the repo is not one the
workspace declares (`not-covered`); a conversation dispatched it and
`posterIsOperator` is not `true` (`operator-required`); its adapter or model
fails the remote-pin validation `queue.validatePin` applies; or the issue
already has a live or queued run here (`already-running`). Otherwise it acks
the trigger under the addressed agent and runs the pipeline on its own
scheduler with the adapter `run` resolves, under a fresh run id; the ack's run
id is only the run's `remoteRunId`. Before running, the daemon posts a
`stage_started` event (stage `issue-pickup`, `repo`, `issueNumber`, origin
`local_cli`) for the ack's run id: the platform creates a run row only from a
start event naming repo and issue, so without it the terminal report is
dropped. A failed start is logged and the run still goes ahead (#3699).
Headless trigger runs share one slot pool with serve's autonomous scheduler
(#3708): together they run at most the workspace's resolved max-concurrent,
held to the workspace throttle, and at most each repository's per-repo cap. A
further trigger is acked and its start event posted, then waits for a slot,
re-checking the limits as trigger or autonomous runs free slots or the throttle
changes (the limits are reloaded only when a config tier file changes, so an
edit takes effect at the next wake, #4152); autonomous dispatch counts trigger-held slots against its own global
and per-repo limits. A trigger whose issue started running while it waited
never runs, and is reported as `success: false` (#3673). When
the run ends the daemon posts one
`pipeline_done` for the ack's run id: `success: true`, `success: false`, or no
`success` for a cancelled run. A redelivered trigger starts nothing. Every
other relayed command type still expires on the platform when no extension is
attached.

#### A queue item added in the cloud

An issue added to the queue from the app or the dashboard
(`POST /v1/queue/add`, which names the repository) reaches an agent covering
that repository as a `queue_add` command, routed, held while no covering agent
is online and expired after 24 hours exactly as a trigger is (ADR-018). Its
payload is `{type, owner, repo, issueNumber, priority, queueItemId,
workspaceId}`; `workspaceId` is the service's, for routing.
`internal/cloudqueue` handles it, and the daemon never relays it:

1. **It reads the payload.** An owner or repository outside
   `[A-Za-z0-9_.-]{1,100}` (or `.`, `..`), an issue number below 1, or a
   priority other than `critical`, `high`, `medium` or `low` is acknowledged
   `rejected` with `invalid-command:`; an agent or command id outside
   `[A-Za-z0-9_-]{1,100}` is left unacknowledged.
2. **It checks it serves the repository**, against the repositories it
   declares on its registration, case-insensitively. One it does not serve is
   acknowledged `rejected` with `not-covered:`. Several daemons, and several
   editor windows, share one agent id, so this is how the one that does not
   serve the repository steps aside: an `applied` or `already_resolved` from
   another connection of the agent replaces the earlier `rejected`.
3. **It adds the issue to its queue**, under the spelling the workspace
   declares, on the terms every other route has. An issue already in the
   queue, or with a run in the daemon's run registry (a quiet run included),
   is acknowledged `already_resolved` (`already-queued:`, `already-running:`)
   and nothing is added. Otherwise the issue is read from GitHub for its
   title, labels and state; one that cannot be read (`issue-unreadable:`),
   is closed (`issue-closed:`), has more labels than one read returns
   (`labels-unreadable:`) or carries a human-only label
   (`autonomous.exclude_labels`, `human-only-label:`) is acknowledged
   `rejected` and nothing is queued. An epic is queued as its open sub-issues.
   The item keeps the priority it was added with (`requestedPriority` in
   `queue-state.json`), which the queue sync reports in place of the issue's
   priority label.
4. **It acknowledges the command**, `applied` once the item is in the queue,
   on `POST /v1/agents/{agentId}/commands/{commandId}/ack`. Adding the item
   persists the queue, which sends the queue snapshot (`PUT /v1/queue/sync`,
   when telemetry is on), so this machine's row replaces the cloud row the
   acknowledgement removed. Every detail is passed through the shared
   credential registry (`credshape.RedactEgress`), loses its control and
   format characters, and is cut to 2,000 bytes; an unexpected error is
   logged here and reported only as `cannot-queue:`.

A command is acted on once per daemon. The first copy claims its id; a copy
delivered while it is handled is dropped, and one delivered after it was
answered re-sends that answer without queueing again. When the
acknowledgement finds the command already taken (409 `ALREADY_ACKED`: another
daemon of the agent applied it first, or it was cancelled), the item this
command queued is taken back while it still waits for a slot.

The extension's agent is a separate agent covering the same repositories, so
the service may place a `queue_add` there instead. The window hands its copy
to its daemon with the `agent.queueAdd` IPC method (`{agentId, commandId,
payload}`), and the daemon handles it as above, acknowledging it under the
window's agent id. A daemon with no platform configured refuses the hand-over,
and the window leaves the command unacknowledged.

The extension acknowledges every command it consumes exactly once (#2334): a
trigger with the run it starts, except that a trigger naming a conversation
turn (`conversationTurnId`) or a poster (`posterIsOperator`) is acknowledged
`rejected` with `operator-required:` unless `posterIsOperator` is exactly
`true` (#1894); a run verb (`cancel`, `pause`, `resume`) as
`applied`, as `already_resolved` when the run was already in the state the
verb asks for (a pause of a paused run, a resume of a run that is not paused,
#2341), or as `rejected` with the reason it could not act; an `approve` or
`reject` as `rejected` with `no-approval-gate` (see below); a conversation turn
type not at all, since the first acknowledgement decides a turn (#1569); a
`queue_add` not at all, since it hands it to its daemon (#2440); any
other type as `rejected` with `unsupported-command`. The
platform keeps the status a pause or resume set unless the ack is
`rejected`, which makes it restore the run's earlier status. Delivery is
at least once, so a copy of a verb or an unsupported command that arrives
again is not carried out again; it re-sends the first copy's ack only when
that ack did not reach the platform. A second copy of a trigger is refused by
the platform at its ack and starts nothing. A trigger, or a verb with no
`runId`, for a repository that is not open in the window is left for the
window that has it.

Only the window that holds a run answers a verb for it (#2340). The platform
sends a command to every connection that shares the agent id, so every window
on the machine receives the verb, and the first acknowledgement ends it. A
window holds a run while one of its slots carries the run id, and from the
moment the ack of the run's trigger comes back until that slot opens: while
the run waits to be queued (a fill can hold the queue for as long as Go takes
to read the issues' blockers), while it is queued, and while its worktree is
being created. The queued item carries
the run id (`remoteRunId` on the queue item), and the slot adopts it from the
item it dequeues, so a window still holds a queued run after a reload. A
reload or close keeps the queue too (#2396): `queue.dropProcessing` removes
only the items of the runs that end, puts each dispatch the window had not
begun to start back to waiting (named in `handBack`, or by the `dispatch`
token of a `queue.dequeueIndependent` whose answer the window never read),
and ends dispatch in that daemon. Stop All clears the queue.

A trigger for an issue the operator already queued here serves that work
instead of queueing the issue twice (#2344). The window places the run in one
turn with its fill's dequeue, so the dequeue cannot take the issue between the
two: a trigger for an issue still waiting in the queue attaches its run id to
the waiting item (`remoteRunAttached`), and one for an issue whose dispatch is
already on its way to a slot (dequeued, or creating its worktree) attaches to
that dispatch, whose slot then adopts the run id. A trigger for an issue
queued or dispatched here for another platform run, or taken from the queue
by anything else, is refused `already-queued` before its ack; one whose slot
is already open is left alone, as before. A trigger that asks for its own
adapter and model (#1656) is never served by the operator's work for the
issue, which runs on the operator's: it is refused `already-queued` when that
work is queued or dispatched here (Go's `queue.validatePin` checks it, and the
window again just before the ack), and is never attached to it.

A pause or resume that arrives before the slot opens is refused as
`not-started`. A cancel applies (#2344): it tombstones the run id, takes the
run off the queue if no fill has taken its item yet (`queue.removeRemoteRun`,
which touches no other item), and the dispatch drops a tombstoned item
wherever it is, waiting for an earlier start or with its worktree being
created, last in the tick its slot would open, so no slot ever opens for it.
A cancel that arrives while the trigger's run is still being queued applies
as well: nothing is queued for it, and a run the enqueue had queued already is
taken back out. So does one that arrives while a fill's dequeue of the run is
in flight: Go leaves a dequeued item to its dispatch, which drops it. A cancel
that finds the run nowhere here, nor in the latest queue state when the queue
cannot be read, is refused `no-active-run` and tombstones nothing, so it never
drops a run it said was not here. A tombstoned run is never put back in the queue, which
outlives the in-memory tombstone across a window reload: not when the
dispatch ceiling drops during the fill, and not when its slot fails to start.
A run attached to the operator's own item or dispatch is detached instead:
the operator's work stays queued, or goes on to its slot, as it was before
the trigger. The tombstone is keyed by the platform run id, so a later trigger
of the same issue runs. An issue removed from the queue since (Clear Queue,
Remove from Queue, a halt's drain) will never start, and the window no longer
holds its run. The holder answers whichever repositories it has open now, so a
manifest reload that drops the run's repository does not silence it. A window that does not hold the run never applies the verb, and
never refuses it ahead of the holder's answer: a refused pause or resume
makes the platform put the run back to its earlier status, so such a refusal
would undo the holder's hold. When no window holds the run, the verb is still refused, `no-active-run`,
within about two seconds (#2357). The windows of a machine agree on it
through a ledger in the machine-state directory, `STATE/agent-commands/`:
each window lists every platform run id it answers for (`holders/<pid>.json`:
its slots, the dispatches on their way to a slot, the triggers it is
queueing, the runs its queue carries, and the paused runs a reload ended
there), from the moment it is wired, after reading its queue, which after a
reload can carry runs no queue change announces, and again on every daemon
reconnect. A window that closes or reloads lists the runs it held as closed
(`holders/<pid>.closed.json`, a file of its own, so a listing write still in
flight cannot replace it), and the others still honour that for a minute, so
its runs are not refused while it comes back; any other listing counts only
while its process lives. A window
that left a verb to such a listing looks at it again once the listing lapses,
and refuses it then when no window lists the run again, rather than leaving
it to expire. That refusal says the window that held the run has closed, not
that no pipeline carries it: a window closed for good can still carry the run
in its queue and start it, under the same run id, when it opens again, which
matches what the platform records for a refused verb (not applied, the run as
it was). The first window to answer a command claims it
(`answers/<command id>`, created exclusively, naming the window, and marked
answered once its acknowledgement reached the platform); a claim whose window
is gone before it answered is taken over by one window, which answers
instead, and an answered claim never is. The holder claims the answer before
it applies the verb. The verbs for one run are applied in the order they
arrived: each takes its run's turn on arrival, before the holder check and
the claim, which take as long as the disk. A
window that does not hold the run waits two seconds, and refuses only when
it still does not hold it, no window lists the run, and it claims the answer
first. So the platform receives one acknowledgement per command, the holder's
whenever a window holds the run. A holder that finds the answer claimed
already still applies the verb and answers: the window that answered first
could not see the run held, and the platform takes the holder's later
`applied` over that refusal. A ledger that cannot be read or written refuses
nothing, and the verb then expires as before. Windows still on an extension
from before the ledger list nothing, so while a machine runs both, a newer
window can refuse an older window's run first; reloading every window ends
that. A verb with no `runId` names no run, and every window that has the
repository open refuses it as `invalid-payload`.

A platform `pause` holds a run in the window that executes it (#2334): the
slot's pipeline call stays in flight at the stage boundary, and a `resume`
lets that same call continue. A window reload ends the call, and the daemon
that owned the run's runtime with it; the paused snapshot
(`runtime-<issue>-<run>.json`) is all that is left. It records the platform
run id (`remoteRunId`, #2339) and its owner process (`ownerPid`). Every
window on a worktree of the clone reads the same snapshots, so the window
that finds such a snapshot when it activates, with the owner gone, holds the
run for the platform's verbs only when it claims it first in the remote-run
ledger (`claims/<run id>.json`; a claim whose window is gone is taken over),
and lists it there. The window scans the clone of every repository it has
open, not only the primary one, since a run of a linked repository pauses in
that repository's clone; a Resume of such a run queues the issue for its own
repository. The window holds every such run before it shows the first Resume
prompt, so a run waiting behind another prompt is answered too.
A `resume` is refused `resume-in-window`: only the window's Resume prompt can
continue the run, as a new run. A `pause` is `already_resolved`. A `cancel`
ends the run: the window consumes the paused snapshot, so neither its Resume
prompt nor a later activation brings the run back (Resume on a prompt still
on screen starts nothing), gives the claim up, and acknowledges `applied`; a
snapshot it cannot remove keeps the hold, and the cancel is refused
`apply-failed`. Consuming a snapshot renames it away before removing it: a
rename has one winner, where two concurrent unlinks of one file can both
succeed, so a cancel and a Resume, or the Resumes of two windows, never both
take one snapshot. Once the
prompt's Resume starts the new run, the window no longer holds the platform
run: the new run does not report under its run id, so the platform run stays
paused, and its later verbs are refused `no-active-run`, until a platform
`resume` can continue the run itself. A snapshot whose owner is alive is
another window's live run, which answers for itself. Continuing the run from a
platform `resume` waits for ADR-017's consume-on-claim step (step 8), so that
a platform resume and the local prompt cannot both start a run from one
snapshot.

No local run waits for a platform `approve` or `reject` (#2336). The verbs
name a run's `stage` and `gateType`, one of the platform's quality-gate types
(`lint`, `type-check`, `tests`, `build`, `security`), but nothing in a local
run holds for such a decision:

- the pipeline evaluates its quality gates itself, and a failing gate fails
  the stage, which the pipeline's own retry and recovery then handle;
- the architecture-approval check ends the run before `feature-dev` and is
  approved on the issue (the `approved:architecture` label or an approval
  file), not on a run, and a new run picks the approval up;
- a decision request in the attention queue is resolved by its own command,
  `attention_resolve`, which the daemon applies.

The window that holds the run therefore refuses both verbs, `rejected` with
`no-approval-gate`, and the extension keeps no approval state for them to
release. A gate that holds a run for a human decision would be the place to
wire them.

The workspace `throttle` (#2337) caps how many runs the workspace executes at
once, optionally until `resumeAt`. The platform keeps it on the workspace and
publishes a `throttle` command straight to the agent the workspace is linked
to (the last agent that registered it), never through the router:
`{action: "set", maxConcurrent, resumeAt}` or `{action: "cleared"}`. When that
is the daemon's agent, the daemon relays it like any other command.

The command names no workspace, and every window of a machine shares one
agent while each serves its own workspace. The registration response's
`throttle` is no better: it is the strictest cap across every workspace linked
to the agent. So the extension never applies a payload. Each window reads the
throttle of its own workspace, found by its manifest's `workspace.name` slug,
from the platform's workspace list (`GET /v1/workspaces`), and a window whose
manifest names no workspace has none. It reads again whenever the throttle may
have changed: on a `throttle` command, when its command stream (re)connects,
on every authenticated session event (sign-in, restore, and each token
refresh), and when the manifest is reloaded. Reads run one at a time, and a
read asked for during another runs again after it, so an older read never
undoes a newer change; a read that fails changes nothing.

- Dispatch opens no slot above the lower of `pipeline.max_concurrent` and
  `maxConcurrent` while the throttle is in force. The cap is applied where the
  extension decides concurrency (`ConcurrentPipelineManager`'s available slot
  count), and checked again before each start of a batch, so a throttle that
  lands mid-fill puts the rest of the batch back in the queue. A slot already
  running is never stopped, and a cap below the running count opens nothing
  until enough of them finish. The autonomous scheduler can still hand issues
  to the queue; they wait there for a slot.
- Clearing or raising the throttle, or reaching `resumeAt`, fills slots from
  the queue at once, as a finished slot does.
- The throttle is followed only while the platform session is authenticated.
  The applied throttle is kept in the window's workspace state with its
  workspace slug, and restored when the session is, so a reload holds
  dispatch before the first read. Signing out, or losing the session, lifts
  the cap and forgets it; with the platform disabled nothing is applied.
- The Queued Issues header shows the cap while one is in force, and Resume
  Queue names it when it holds every slot.
- The window acknowledges the command `applied` once its read is applied, or
  `rejected` with `apply-failed` when the read failed; an invalid payload is
  refused `invalid-payload`. A window with no platform session leaves the
  command to the windows that have one.

The Go side follows the same throttle for the work it starts itself (#2352):

- The daemon follows the throttle of the workspace it serves, with or
  without the extension. It reads it from the platform's agent throttle
  endpoint (`GET /v1/agents/{agentId}/throttles`) under the agent it
  registered, with its license key, or with the session when the extension
  has handed it one. The endpoint lists every workspace the agent covers,
  each with its own throttle: a workspace of a team the account is on that
  links a repository the agent declared at its last registration, so the
  daemon's registration declares its workspace's repositories (`repos`). The
  daemon finds its workspace by the slug its manifest names and by team, and
  applies that workspace's throttle alone, never the strictest of several; a
  workspace the endpoint does not list has none, and a manifest that names
  no workspace has none. The registration names no team, so the platform
  writes the workspace to the account's default team; with a session the
  daemon reads which team that is (`GET /v1/teams`, once per session) and
  matches slug and team. Without one it matches the slug alone, and when
  workspaces of several teams share the slug it applies none of them, keeps
  the last throttle it read, and logs that it cannot tell them apart.
- It reads after every agent registration, on every `throttle` command its
  agent receives (which it still relays to the extension, whose window
  acknowledges it), each time its command stream opens, so a throttle set
  or cleared while it was disconnected is learned, and whenever the session
  is installed or cleared. Neither the command's payload nor the
  registration response's agent-wide `throttle` is applied. Reads run one
  at a time, each bounded to 30 seconds so one that never answers holds back
  no later read, and a read asked for during another runs again after it.
  Nothing polls: a read that fails is logged, changes nothing, and is tried
  again on the next heartbeat (every 30 seconds), no sooner than the
  platform's `Retry-After` when it answered 503. Until a read succeeds
  nothing is capped; a throttle read before is kept until its `resumeAt` or
  the next read that succeeds. Until its agent is registered, and while its
  reads fail, the daemon reports the throttle unread, so a headless
  scheduler asking it keeps the throttle it learned before.
- The autonomous scheduler holds the runs it dispatches without the extension
  (the Go queue, or the cloud dispatcher) below the lower of its configured
  concurrency (`pipeline.max_concurrent`) and the throttle's cap, and the
  auto-scheduler loop (`nightgauge pipeline run --auto`) starts nothing while
  as many pipelines run as the cap allows: it checks before reading the board
  and again after, for a throttle that arrived meanwhile, and an epic's waves
  start no more sub-issues at once than the cap leaves room for. Work the
  scheduler hands to the extension is capped where the extension opens slots,
  never a second time. A running pipeline is never stopped, and a cap below
  the running count starts nothing until enough of them finish. A change, or
  the throttle reaching `resumeAt`, wakes the scheduler at once.
- A headless scheduler (`nightgauge autonomous run` or
  `nightgauge pipeline run --auto`) registers no agent of its own, so it asks
  the daemon serving the same workspace (`platform.workspaceThrottle` on the
  workspace socket) before it starts, so its first dispatch already follows
  the answer, then every 30 seconds; that is a local socket call, not a
  platform request. A daemon that cannot be reached changes nothing, and
  neither does one that follows the throttle but has not read it yet
  (`platform.workspaceThrottle` answers `unread`): a throttle the daemon
  reported before is kept, until its `resumeAt` or until a daemon reports the
  workspace's throttle again, and the log says so. A daemon that follows no
  throttle, because it is not connected to the platform (no license key),
  lifts it. With no daemon serving the workspace, the throttle is not
  followed.

## CLI Command Reference

This section is the canonical reference for all `nightgauge` subcommands.
Skills and plugin commands reference these commands instead of shell scripts.

### Backlog Operations

#### `backlog preflight`

Validates backlog issues are pipeline-ready by running 5 deterministic checks
(Checks 2.1–2.5 from `skills/nightgauge-backlog-preflight`). Implements
audit appendix row B26.

**Usage:**

```bash
nightgauge backlog preflight [flags]
```

**Flags:**

| Flag        | Default | Description                                                              |
| ----------- | ------- | ------------------------------------------------------------------------ |
| `--owner`   | config  | GitHub repository owner                                                  |
| `--repo`    | config  | GitHub repository name                                                   |
| `--status`  | `Ready` | Project board status filter                                              |
| `--focus`   | `all`   | Checks to run: `all`, `labels`, `criteria`, `dependencies`, `greenfield` |
| `--issue`   | `0`     | Single issue number (0 = all issues in `--status`)                       |
| `--project` | config  | Project board number                                                     |
| `--json`    | `false` | Output results as JSON                                                   |

**Exit codes:**

| Code | Meaning                                          |
| ---- | ------------------------------------------------ |
| `0`  | All checks pass (no findings)                    |
| `1`  | Findings found (one or more validation failures) |
| `2`  | Config or IO error                               |

**JSON output schema (`BacklogPreflightReport`):**

```json
{
  "v": 1,
  "owner": "nightgauge",
  "repo": "nightgauge",
  "status": "Ready",
  "focus": "all",
  "findings": [
    {
      "issue_number": 42,
      "issue_title": "Add photo upload",
      "finding_type": "missing_type_label",
      "severity": "high",
      "detail": "#42 \"Add photo upload\" has no type:* label",
      "suggestion": "Add one of: type:feature, type:bug, type:docs, ..."
    }
  ],
  "summary": {
    "total_issues": 10,
    "issues_clean": 9,
    "issues_flagged": 1,
    "by_finding_type": { "missing_type_label": 1 },
    "by_severity": { "high": 1 }
  },
  "generated_at": "2026-04-30T15:00:00Z"
}
```

**Finding types:**

| `finding_type`             | Severity | Description                                   |
| -------------------------- | -------- | --------------------------------------------- |
| `missing_type_label`       | high     | Issue has no `type:*` label                   |
| `missing_size_field`       | medium   | Issue has no Size board field                 |
| `missing_priority_field`   | medium   | Issue has no Priority board field             |
| `weak_acceptance_criteria` | high     | Body < 100 chars or fewer than 2 checkbox ACs |
| `dependency_cycle`         | high     | Circular `blockedBy` relationship detected    |
| `greenfield_warning`       | low      | Missing expected project structure file       |

**Examples:**

```bash
# Validate all Ready issues, JSON output
nightgauge backlog preflight --status Ready --json

# Check labels only (fast — no API calls per issue)
nightgauge backlog preflight --status Ready --focus labels

# Validate a single issue
nightgauge backlog preflight --status Ready --issue 42 --json

# Check project structure (no GitHub calls)
nightgauge backlog preflight --focus greenfield
```

When the greenfield check reports a missing complexity model, initialize the
canonical baseline with `nightgauge outcome init`. The same initializer runs
automatically when the Go outcome recorder observes its first completed run.

### Skill Composition (Issue #78 / ADR 016)

`nightgauge skill render` is the **one** composer for a stage's executable
skill text: frontmatter parsing, `_includes` expansion, model-overlay
resolution, and absolute-path rewriting. `internal/skillrender` owns all of it;
the Go scheduler calls the package directly and every other host calls this
verb. Adding overlay resolution to a second implementation is the drift
liability the verb exists to remove.

Authoring guidance — the cascade in prose, the `<!-- overlay -->` anchor, the
authoring rules, and how to add a model — lives in
[MODEL_ADAPTATION.md](MODEL_ADAPTATION.md). What follows is the CLI reference.

```bash
# Base-only render — no model resolves no overlay keys
nightgauge skill render --stage feature-dev --skills-root ./skills

# Overlay-aware render
nightgauge skill render --stage feature-dev --model claude-opus-5 --skills-root ./skills

# What resolved, and why
nightgauge skill render --stage pr-merge --model opus --skills-root ./skills --json

# Body and provenance in one spawn — the extension's path (#79)
nightgauge skill render --stage pr-merge --model opus --skills-root ./skills \
  --json --include-content
```

| Flag                | Meaning                                                            |
| ------------------- | ------------------------------------------------------------------ |
| `--stage`           | Pipeline stage to render (required)                                |
| `--model`           | Concrete registry id or tier band; empty renders base-only         |
| `--adapter`         | Selects the provider for tier resolution (`claude`, `codex`, …)    |
| `--skills-root`     | Skill tree to search, **repeatable, first wins**; default below    |
| `--json`            | Emit the provenance envelope instead of the composed text          |
| `--include-content` | With `--json`, carry the composed text in the envelope's `content` |

**A missing include is an error.** `skill render` exits non-zero when an
`<!-- include: -->` target or a phase-include target cannot be read, and names
each one. An absent overlay still renders base-only (ADR 016 §2).

**`--include-content` exists so a host needing both halves renders once.** The
extension builds a prompt from the body _and_ a CLI allowlist from the
frontmatter tool lists; without the flag that is two spawns, which is not
merely wasteful — two renders are two filesystem snapshots, so an edit landing
between them yields tool declarations describing a different document than the
body. It requires `--json` and refuses without it rather than silently no-opping.

**`--skills-root` names the trees `render` searches.** Without it, `render`
searches the list `nightgauge skill roots` prints for the checkout the current
directory belongs to (#3774): `$NIGHTGAUGE_SKILLS_ROOT`, the trusted bundle
beside the binary, `<git toplevel>/skills`, then the plugin clone. That is one
resolver, not a guess, so an extracted release archive renders its own
`skills/`; a stale `~/.codex/skills` copy is never searched (#196).

**`nightgauge skill roots` answers the list** (#2718). `skillrender.ResolveRoots`
is the only implementation of the order, and every host uses it:

```bash
nightgauge skill roots --workspace /path/to/worktree --json
nightgauge skill roots --workspace "$PWD" --bundle "$EXT/dist/skills" --workspace-first --json
```

| Flag                | Purpose                                                             |
| ------------------- | ------------------------------------------------------------------- |
| `--workspace`       | Checkout whose `skills/` is searched; omit for no workspace root    |
| `--bundle`          | Skills tree the build ships; replaces the one beside this binary    |
| `--workspace-first` | Rank the workspace ahead of the bundle (Development and Test hosts) |
| `--json`            | Emit `{"v":1,"roots":[...]}` instead of one root per line           |

The extension passes `--bundle` because its self-healed path (#3883) is a fact
the binary cannot see and its binary may come from PATH. The override is read
only from `$NIGHTGAUGE_SKILLS_ROOT`. A failed call fails the stage: the extension
has no ordering of its own to fall back to.

**The Go-direct path (`nightgauge run`, the scheduler) has no host to ask**, so
it uses the same resolver with the bundle beside the binary and, on a pipeline
run, the issue's worktree as the workspace. It searches, in order:
`$NIGHTGAUGE_SKILLS_ROOT` when set, then the bundle: `skills/` beside the
binary (an extracted release archive or the Homebrew Caskroom, which ship it
since #3774), else `<prefix>/skills` beside a binary installed as
`<prefix>/bin/nightgauge` (the extension's `dist/` layout, or a hand install
such as `~/.local/share/<name>/{bin,skills}`); then `<workspace>/skills`, then
the Claude Code plugin's marketplace clone,
`~/.claude/plugins/marketplaces/nightgauge-plugins/skills` (under
`$CLAUDE_CONFIG_DIR` when set), when it exists and passes the trust rule below
(#3755, #4008). An installed build
therefore runs the skills it shipped, even in a checkout of this repository, and
the workspace still supplies a skill the bundle lacks (#2718). The marketplace
clone tracks `#stable`, not the binary, so it is always last: it serves a
terminal install with no bundle and no checkout, such as `go install`. A
packaged extension searches the same order; an Extension Development or Test
host searches the override, the workspace, the bundle, then the plugin.
A binary with none of these finds no skills: install the Claude Code plugin, set
`NIGHTGAUGE_SKILLS_ROOT`, put `skills/` beside the binary, or use the prefix
layout (#2220). Release archives do not ship `skills/` (#3798).
The bundle is used only when its directory (a symlink's target) is not group-
or other-writable and is owned by the current user or root (#3774): it outranks
the workspace, so a binary unpacked into a shared-writable directory must not
run a tree someone else planted. The first layout that exists decides; a
refused flat `skills/` does not fall through to the prefixed one. A `skills`
symlink must also be owned by the current user or root and sit in a directory
that is theirs and not group- or other-writable, so nobody else can retarget
it; the resolved target, not the link, is the root used (#3793). Every hop of
a symlink chain is judged that way, and so is the directory holding a plain
tree. Each such directory's ancestors must be owned by the current user or root
and not group- or other-writable unless sticky (`/tmp`), and every entry inside
the tree must be private and trusted; symlinks inside the tree are not followed
(#3790). Extract an archive with a private umask (`022` or stricter). A refused
tree is named, with the path judged and the reason, by `nightgauge skill roots`
on stderr (`bundle refused: ...`), by the scheduler's log, and by the doctor's
`skills` check. The plugin's marketplace clone renders into prompts too, so it
is held to the same rule and is searched only when it passes (#4008); a refused
clone prints `plugin refused: ...` from `skill roots` and `skill render`, logs
`omitting the plugin skills tree`, and is named by the doctor.
`nightgauge doctor` reports the `skills` check: whether this binary can locate
every stage's `SKILL.md`, and the roots it searched.

**Resolution cascade** (ADR 016 §2, as amended by #582), general to specific,
shared before skill-specific — provider, then the concrete id. The band
segment was retired with the band vocabulary (#582); band names remain valid
as `--model` INPUTS (resolved through the registry to a concrete model), but
no band-keyed overlay file is consulted:

```text
_shared/anthropic → _shared/claude-opus-5
  → <skill>/anthropic → <skill>/claude-opus-5
```

Fragments are **composed, not replaced**; later ones may countermand earlier
ones. Missing fragments are skipped silently — absence is the norm.

**Injection site**, in precedence order: an explicit `<!-- overlay -->` anchor;
otherwise immediately after the skill's context includes (the
`PIPELINE_CONTEXT.md` / `AUTONOMY_CONTRACT.md` region), which is read before
the procedure rather than buried under it; otherwise the top of the body.

**Fail-open at every step, exit 0.** An unknown model, a local model
(a local OpenCode endpoint has no registry entries by design), or an unreadable
fragment all render base-only. A malformed overlay must never take down a run.

**The path rewrite runs exactly once, here.** It is deliberately _not_
idempotent: an already-absolute `/abs/skills/_shared/` still contains the
`skills/_shared/` needle, so a second pass expands it to
`/abs//abs/skills/_shared/` and every read directive points at nothing —
the #196 failure the rewrite exists to fix. `execution.BuildPrompt` therefore
consumes an already-composed body and must not rewrite again;
`TestRewriteIsNotIdempotent` pins the property. Since #79 the extension's
`buildSkillPrompt` carries the same contract on the TypeScript side, and the
one place that still rewrites there is the platform-injected-content path,
whose body never passed through the binary.

> Testing this needs a skills root that literally ends in `skills` — the
> production layout. Under a bare temp root the rewritten path contains no
> `skills/` segment, nothing is left for a second pass to match, and a
> double-rewrite mutation survives. That is a fixture defect, not a weak
> assertion; the doubled separator is the corruption's signature.

**Frontmatter tool lists are reported verbatim.** `allowed_tools` is what the
skill declares. Dropping `AskUserQuestion` at parse time was a headless
execution policy applied by a composer that cannot know its caller — the same
render serves the interactive dispatcher, where that tool is the point.
Headless callers (the Go scheduler, the extension's headless path) apply
`skillrender.FilterHeadlessTools`; interactive ones deliberately do not.

### Preflight Operations

Pre-submission gate verbs that replace the bash + python3 + sed chains in
`skills/pr-preflight/SKILL.md` (audit row B40, skill-survey rows 57-60).
Each subcommand exits non-zero when findings exist, so they chain cleanly in
CI or git pre-push hooks. The exit-code semantics intentionally diverge from
sibling `scan` and `docs` verbs: preflight is a gate, scan is a counter (except
`scan diff-secrets`, which gates pr-create).

```bash
# Validate relative markdown links resolve (wraps `docs check-links`)
nightgauge preflight links --root . [--target FILE] [--section "## Heading"] \
  [--exclude-templates] [--json]

# Validate JSON / YAML file syntax
nightgauge preflight syntax --workdir . [--json]

# Detect committed secrets (wraps `scan secrets`, gate exit codes)
nightgauge preflight secrets --workdir . [--json]

# Fail when a skill include directive points at a file that does not exist (#337)
nightgauge preflight skill-includes --root . [--tree DIR] [--json]

# Fail when a built skills tree would not render every stage completely (#2761)
nightgauge preflight skill-bundle --skills-root DIR [--source-root DIR] [--json]

# Fail when a skill SKILL.md contains a direct `gh ` call (forge-abstraction gate)
nightgauge preflight skill-no-direct-gh --root . [--json]

# Fail when a skill file hits a mechanical authoring anti-pattern
nightgauge preflight skill-anti-patterns --root . [--json]

# Fail when a skill embeds a non-portable (VSCode-extension) binary path
nightgauge preflight skill-portability --root . [--json]
# ADR 016 overlay gate: rules overlay-key, overlay-budget, overlay-registry-fact,
# thinking-effort (fail); base-skill-purity, overlay-override (warn). Exit 0/1/2.
nightgauge preflight skill-overlays --skills-root skills [--json]

# Fail when disabled thinking is paired with an effort the model rejects (#76)
nightgauge preflight thinking-effort --model opus --effort max [--stage feature-dev] [--json]

# Fail when the unobserved-mechanism rule is missing, or a mitigation is untracked (#1263)
nightgauge preflight mitigation-rule --root . [--json]

# Fail when an AGENTS.md committed at HEAD carries generated Codex steering (issue 1675)
nightgauge preflight managed-steering --root . [--fix] [--json]
```

**Exit codes (uniform across the family):**

| Code | Meaning                                                  |
| ---- | -------------------------------------------------------- |
| 0    | Clean — gate passes                                      |
| 1    | Findings present — gate fails                            |
| 2    | Hard error (unresolvable workdir/root, internal failure) |

**Subcommand details:**

| Subcommand            | Wraps                  | Stable JSON schema (v1)                                                                                                              |
| --------------------- | ---------------------- | ------------------------------------------------------------------------------------------------------------------------------------ |
| `links`               | `internal/docs.Run`    | `v, root, files_scanned, links_total, links_broken, findings, warnings`                                                              |
| `syntax`              | `internal/preflight`   | `v, workdir, files_scanned, files_invalid, findings[{file, line, format, error}], warnings`                                          |
| `secrets`             | `internal/scan.Run...` | `v, workdir, patterns{generic_kv,...}, total, warnings`                                                                              |
| `skill-includes`      | `internal/preflight`   | `v, root, trees, files_checked, findings[{file, line, target, resolved, directive}], warnings`                                       |
| `skill-bundle`        | `internal/preflight`   | `v, skills_root, source_root, files_checked, renders_checked, findings[{rule, path, detail, render}], warnings`                      |
| `skill-no-direct-gh`  | `internal/preflight`   | `v, root, skills_checked, skills_exempted, findings[{skill, file, line, match}], warnings`                                           |
| `skill-anti-patterns` | `internal/preflight`   | `v, root, files_checked, findings[{check, file, line, match}], warnings`                                                             |
| `thinking-effort`     | `internal/preflight`   | `v, thinking_disabled, checked, findings[{source, model, effort, max_allowed, message}], warnings`                                   |
| `skill-portability`   | `internal/preflight`   | `v, root, files_checked, findings[{skill_file, line, check, match}], warnings`                                                       |
| `skill-overlays`      | `internal/preflight`   | `v, skills_root, files_checked, budget_bytes, findings[{file, line, rule, severity, message, fix}], warnings, exempt[], overrides[]` |
| `managed-steering`    | `codexprovision`       | `v, root, files_checked, findings[path], fixed[path]`                                                                                |

**`skill-bundle` rule enum:** `dead_include`, `render_failed`, `unresolved_path`,
`file_set`. It validates a built tree: `release.yml` and `staging.yml` run it on
the skills extracted from each VSIX, and `ci-local.sh` on `dist/skills`. Each
stage renders for the full and compact profiles under each overlay the tree
carries, with every phase include supplied, and each skill path in the result
must exist under the tree. `--source-root` adds the file-set comparison, the only
check that sees a dropped overlay. An empty tree fails; an absent one exits 2.

**`syntax` finding format enum:** `"json"` or `"yaml"`. Empty files are
treated as valid (matches `python3 -m json.tool` and `yaml.safe_load`
behavior). Files larger than 5 MiB are skipped with a warning. Excluded
directories: `.git`, `node_modules`, `vendor`, `dist`, `build`, `coverage`,
`.next`, `out`.

**`skill-anti-patterns` check enum:** `nested_reference` (a supporting file
points at another supporting file), `backslash_path` (a Windows `\` path
separator), `missing_toc` (a long supporting file lacks a `## Contents`
heading). The `skill-no-direct-gh` gate honors an allowlist
(`scripts/lint-skills/allowlist.txt`) for the un-migrated forge tail.

**`managed-steering` — generated steering never ships (issue 1675).** A Codex
stage reads baseline steering from a managed block the pipeline writes into
`AGENTS.md` for the stage. The block is never committed: every pipeline-owned
commit stages `AGENTS.md` without it, every stage ends by stripping it from the
working tree and repairing a commit the stage's own agent made while it was
present (one `chore(agents): remove generated Nightgauge steering from
AGENTS.md` commit, pushed when the leaked commit was already the upstream tip),
and the deterministic pr-create push repairs the tip before publishing. This
verb finds a block that was committed anyway — for example by a version that
predates the guard — in any `AGENTS.md` tracked at `HEAD`. `--fix` removes it
from the working-tree file and leaves the change uncommitted for review.

**`mitigation-rule` — the unobserved-mechanism gate (#1263).** Two mechanical
halves of one rule that is otherwise pure judgement.

The rule: **do not land a retry, a fallback, a widened timeout, or added
tolerance for a failure whose mechanism has not been directly observed.** During
an investigation into a nightly sweep that had been red for five weeks, two
pieces of code shipped as "instrumentation", each encoding an unverified
hypothesis about a failure nobody had yet observed. A **magic-link redelivery
retry**, framed as a question rather than an answer, would have re-hidden the
real bug the moment anyone fixed it — converting a genuine regression of "one
tap signs you in" back into a green run. A **cold-restart probe** reported `no
session was persisted, so verification genuinely never completed` about a session
that _had_ persisted; being read-only, it looked like it could not do harm, but a
stated finding stops the search, and it misdirected the following session for its
entire duration. Both passed review because both were framed as diagnostics, and
neither was ever exercised against a case whose answer was already known.

No linter can tell an observed mechanism from a confident guess. What this gate
refuses is the two silent failures around the rule:

| Check              | Meaning                                                                                                 |
| ------------------ | ------------------------------------------------------------------------------------------------------- |
| `rule_missing`     | a skill that must state the `UNOBSERVED-MECHANISM RULE` does not — a rule nobody can find is not a rule |
| `marker_untracked` | a `NIGHTGAUGE-MITIGATION:` marker names no `issue=` — an undertaking to come back that nothing records  |

Deliberate mitigation is allowed. It carries a machine-readable marker beside the
code, never prose in a doc comment, because prose cannot be swept, counted, or
found again by anyone who does not already know it is there:

```go
// NIGHTGAUGE-MITIGATION: issue=owner/repo#123 mechanism=unobserved
```

A marker counts only inside a comment. The token also appears in this gate's own
constant and in test fixtures that build a marker as data, and a gate that
cannot tell its own definition from a violation fails on its first run — which is
a perfect way to teach everyone to skip it.

Enforcement is `TestMitigationRule_WorkingTreeIsClean`, which `go test
./internal/preflight/` runs **ungated** in CI, for the same reason the other
tree-content guards do: a docs-only edit that drops the rule from a SKILL.md is
exactly the change class a run_heavy gate would skip. The worked example lives in
[`skills/_shared/UNOBSERVED_MECHANISM.md`](../skills/_shared/UNOBSERVED_MECHANISM.md).

**`skill-includes` — the dead-include gate (#337).** `skill render` fails on a
dead include, but only for the files one render composes and only when a stage
runs. A host that loads `SKILL.md` directly never renders it (Claude Code never
expands), so the model receives the literal HTML comment where the shared content
belonged. This gate finds a dead include before merge, in every file. Six shipped stage skills carried
`<!-- include: ../_shared/BATCH_MODE.md -->` against a file that had never been
written, for the whole life of the repository; `pr-merge` carried it as the
entire body of its declared Phase 0.5. (Batch mode itself was later removed,
#366.)

The gate resolves targets with the composer's **own** `IncludePattern`, not a
copy, and reports the captured path **verbatim**. That matters for the second
failure shape: capture group 1 is non-greedy to the first ` -->`, so
`<!-- include: ../_shared/EPIC_HANDLING.md (sub-issue fetch section) -->`
captures the annotation as part of the path. The file exists; the path does
not. Printing the captured string back is what makes that obvious — "target not
found" alone sends a reader hunting for a file sitting right there.

Scope is `SKILL.md` plus supporting files under `_includes/` and `_shared/`,
across both `skills/` and the generated `claude-plugins/nightgauge/skills/`
mirror (a fix applied only to the canonical tree still ships the dead include
to every plugin session until the mirror is regenerated). README files are NOT
scanned — they document the directive shape rather than using it, and
`skills/README.md` carries four such examples.

Enforcement is `TestSkillIncludes_WorkingTreeIsClean`, so the gate runs under
`go test ./...` in CI rather than depending on a workflow step that invokes the
subcommand. The renderer-side companion is `TestRealSkillsRenderClean`, which
now asserts that **no** directive survives expansion.

**`skill-portability` check enum:** `vscode_extension_path` (hardcoded
VSCode-extension binary path), `hooks_frontmatter` (Claude-only completion
hook), and `truncated_binary_cascade` (a fenced bash resolver block missing any
of the PREFLIGHT rungs, the `NIGHTGAUGE_DEV_REPO_BIN` gate and the shim's
signature requirement included, or carrying them out of order, #2928),
`hooks_dir_reference`, `source_repo_path`, `claude_skill_flag` (#2764), and
`bare_binary_invocation` (a bare `nightgauge <verb>` at command position in a
bash block, where `"${NIGHTGAUGE_BIN:-nightgauge}"` is required, #2933), and
`unset_binary_read` (a bash block that reads `$BINARY` without assigning it,
#3334). The cascade check is per block, not per file: one
complete resolver cannot hide a truncated sibling (#365). Scans every `*.md`
under `skills/`; skills must resolve the binary provider-neutrally
(`$NIGHTGAUGE_BIN` → PATH → signature-gated `~/.nightgauge/bin` shim → gated repo
bin → gated canonical-repo bin → `~/go/bin`). See
docs/SKILL_PORTABILITY.md (#4029).

**No subcommand exposes `--fix`.** No deterministic auto-fix exists for broken
links, invalid syntax, committed secrets, or skill authoring issues — each verb
is read-only and reports findings for a human to resolve. (The
command-wrapper-coupled `skill-versions`/`skill-banners` verbs were retired in
#3876 when the skills-canonical contract removed command wrappers — the skill
SKILL.md is now the single source of truth, so there is nothing to reconcile.)

**Divergence from `scan secrets`:** identical JSON shape, different exit
code. `scan secrets` always exits 0 (counter); `preflight secrets` exits 1
when `total > 0` (gate). Skill authors who want gate semantics should call
`preflight secrets`; rubric scoring should keep calling `scan secrets`.

**Examples:**

```bash
# Single-shot CI gate — chain the read-only checks
nightgauge preflight syntax --workdir . && \
  nightgauge preflight links --root . --exclude-templates && \
  nightgauge preflight secrets --workdir . && \
  nightgauge preflight skill-no-direct-gh --root .

# Inspect specific findings
nightgauge preflight syntax --workdir . --json | jq '.findings[]'
```

### Setup Operations

Project-bootstrap verbs that emit fixed templates with brownfield-safe skips.
Replaces the heredoc-based config emission in
`skills/smart-setup/SKILL.md` (audit row B37). Templates live under
`internal/setup/templates/*` and are embedded at compile time via
`//go:embed`.

```bash
# Emit any combination of tsconfig, vitest, eslint, prettier, ci.yml
nightgauge setup scaffold-tooling --workdir . [--select KEYS] [--runs-on LABEL] [--no-policy-check] [--dry-run] [--json]
```

**Key flags:**

| Flag                | Meaning                                                                                   |
| ------------------- | ----------------------------------------------------------------------------------------- |
| `--workdir`         | Project root (default: CWD)                                                               |
| `--select`          | Comma-list: `tsconfig`, `vitest`, `eslint`, `prettier`, `ci`. Empty = all five.           |
| `--runs-on`         | Runner label written to `ci.yml` `runs-on` (default `ubuntu-latest`), e.g. `self-hosted`. |
| `--no-policy-check` | Skip reading the repository's GitHub Actions policy.                                      |
| `--dry-run`         | Report outcomes with `bytes` set to template length but write nothing.                    |
| `--json`            | Stable v1 JSON schema (parsed by `smart-setup` Phase 4.5).                                |

**Stable JSON schema (v1):**

| Field      | Type     | Notes                                                                                                                                                   |
| ---------- | -------- | ------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `v`        | int      | Always 1; bumping requires field-rename or enum addition.                                                                                               |
| `workdir`  | string   | Absolute path that was scanned.                                                                                                                         |
| `selected` | string[] | Requested template keys after normalization (canonical order).                                                                                          |
| `detected` | object   | `package_json_found`, `node_version`, `has_typescript`, `has_vitest`, `has_eslint`, `has_prettier`, `scripts` (gate scripts present in `package.json`). |
| `outcomes` | object[] | One entry per requested key with `key`, `path`, `outcome`, `reason`, `bytes`.                                                                           |
| `ci_steps` | string[] | Gate scripts that became `npm run <script>` steps in `ci.yml`, in step order (empty when `ci` is not selected).                                         |
| `runs_on`  | string   | Runner label written to `ci.yml` (empty when `ci` is not selected).                                                                                     |
| `warnings` | string[] | Non-fatal scan warnings (missing/malformed package.json, etc.).                                                                                         |

**Closed enums:**

| Field                | Values                                                                            |
| -------------------- | --------------------------------------------------------------------------------- |
| `outcomes[].key`     | `tsconfig`, `vitest`, `eslint`, `prettier`, `ci`                                  |
| `outcomes[].outcome` | `created`, `skipped_existing`, `skipped_missing_dep`, `skipped_disabled`, `error` |

**Brownfield-safety contract:** the verb never overwrites. For ESLint it
also probes `.eslintrc.js` and `.eslintrc.json`; for Prettier it probes
`.prettierrc.json` and `prettier.config.js` before writing the canonical
target. When any probe matches, the outcome is
`skipped_existing` and `path` records the existing variant.

**Template provenance:** `tsconfig.json`, `vitest.config.ts`,
`eslint.config.js`, and `.prettierrc` are byte-for-byte copies of the
SKILL.md Phase 4.5 heredocs. `ci.yml.tmpl` is rendered through Go
`text/template` with custom `<% %>` delimiters so GitHub Actions
`${{ ... }}` expressions survive verbatim. It is generated from the
repository rather than fixed:

- One step per gate script that exists in `package.json` — `typecheck`,
  `lint`, `test`, `build`, in that order — each run as `npm run <script>`
  with no appended arguments. Missing scripts get no step; `ci_steps`
  reports what was emitted.
- The Node major version comes from `engines.node` (default `20`) and the
  runner from `--runs-on`.
- Every `uses:` ref is pinned to a full 40-character commit SHA with the
  release tag as a trailing comment (`# v7.0.1`), so organizations with
  `sha_pinning_required` accept the workflow. The pins live in
  `internal/setup/ci.go`.

**Actions policy check:** when `ci` is selected, the verb runs
`gh api repos/{owner}/{repo}/actions/permissions` (and
`.../permissions/selected-actions` when `allowed_actions` is `selected`)
and adds a warning when Actions is disabled or `allowed_actions` would
reject the pinned actions. The check is best-effort: when `gh`, the
remote, or the token's access is missing, it adds a "not checked"
warning and the verb still succeeds.

**Exit codes:**

| Code | Meaning                                                       |
| ---- | ------------------------------------------------------------- |
| 0    | Scan completed (per-file errors land in `outcomes[].outcome`) |
| 2    | Hard error (unresolvable workdir, unknown `--select` key)     |

**Examples:**

```bash
# Scaffold only the CI workflow into a fresh repo, on a self-hosted runner
nightgauge setup scaffold-tooling --workdir . --select ci --runs-on self-hosted --json | jq '.ci_steps, .outcomes[]'

# Dry-run all five templates (reports intended writes, touches nothing)
nightgauge setup scaffold-tooling --workdir . --dry-run --json | jq '.outcomes[].outcome'

# Subset for a TypeScript-only project
nightgauge setup scaffold-tooling --workdir . --select tsconfig,vitest --json
```

### Project Board Operations

```bash
# Add issue to project board (sets Priority, Size from labels)
nightgauge project add <issue-number> [--owner ORG] [--project N]

# Add issue and atomically set Status in a single deterministic call
nightgauge project add <issue-number> --status Ready

# Bulk-add all open issues matching filters to project board
# --bulk: fetches all open issues, adds each to the board (fail-continue)
# --label: filter by label (repeatable); --milestone: filter by milestone title
# Applies project.custom_fields label mappings to each issue (#4079)
# --json: returns { total, added, skipped, failed, errors, mode, items }
nightgauge project add --bulk [--milestone "Sprint 1"] [--label type:feature] [--json]

# Set Priority, Size, and/or Status fields on a board item
nightgauge project set-field <issue-number> --priority P0 --size M --status Ready

# Set date fields on a project board item (ISO 8601 YYYY-MM-DD format)
nightgauge project set-field <issue-number> --start-date 2026-05-01
nightgauge project set-field <issue-number> --target-date 2026-05-15
nightgauge project set-field <issue-number> --start-date 2026-05-01 --target-date 2026-05-15

# Move issue to a status column
nightgauge project move-status <issue-number> <status>

# Sync issue status field (idempotent). --only-from <status> writes only when
# the issue holds that status; otherwise, or when the current status is
# unreadable, it writes nothing and exits non-zero ("yielding <status>").
# After the write it runs origin/<default>'s scripts/automation-trigger.sh (see
# docs/AUTOMATIONS.md#how-triggers-work); --json reports "automation": ok,
# failed or skipped. A trigger failure is a warning: the status is kept.
nightgauge project sync-status <issue-number> <status> [--only-from <status>]

# List project board items
nightgauge board list [--status Ready] [--owner ORG] [--project N] [--json]

# List all views for a project board (GraphQL)
nightgauge project view-list --project N [--owner ORG] [--owner-type org|user] [--json]

# Create a project board view (idempotent — returns existing view if name matches)
nightgauge project view-create --name "Ready Items" --layout board --project N \
  [--filter "status:Ready"] [--owner ORG] [--owner-type org|user] [--json]

# Resolve a project by number (org preferred, user fallback)
# Returns: number, owner, owner_type, id, title, url
nightgauge project resolve --number N [--owner ORG] [--json]

# Ensure required project board fields exist (creates missing, adds missing options)
# Manages: Status, Priority, Size (SINGLE_SELECT); Start date, Target date (DATE); Estimate (NUMBER)
nightgauge project ensure-fields --number N [--owner ORG] [--owner-type org|user] [--json]
```

**Status values**: `backlog`, `ready`, `in-progress`, `in-review`, `done`

**`project add --status` notes**: Accepts canonical names (`Backlog`, `Ready`,
`In progress`, `In review`, `Done`) and lowercase aliases (`backlog`, `ready`,
`in-progress`, `in-review`, `done`). Validation runs before any GraphQL call —
unknown values fail fast with no side effects. Atomic: a non-zero exit
indicates either the add or the status assignment failed; the operation is
idempotent on retry. JSON output (`--json`) includes `"status": "<resolved
canonical>"` (empty string when the flag is omitted).

**`project add --bulk` notes**: When `--bulk` is set, a positional issue number is
forbidden (mutually exclusive). Issues are added sequentially (deterministic, rate-limit safe).
`--label` is repeatable (`--label type:feature --label type:bug`). `--milestone` filters
client-side by milestone title. Errors are accumulated — all issues are attempted even if some
fail. Each added issue gets its `project.custom_fields` label mappings, and a mapped field with
no matching label is cleared (`"cleared": true` in `customFields`; see
[CUSTOM_FIELDS.md](CUSTOM_FIELDS.md)); a failed field write or clear counts the issue as failed. Non-zero exit if any issue failed. JSON output includes `total`,
`added`, `skipped`, `failed`, `errors`, `mode: "bulk"`, and `items[]` (`issueNumber`,
`itemId`, `result`, `customFields`, `error`).

**`project set-field --start-date / --target-date` notes**: Accepts ISO 8601 `YYYY-MM-DD`
format only. Validation runs before any API call — invalid formats fail immediately with no
side effects. Date fields must already exist on the project board (use `ensure-fields` to
create them). Can be combined with `--priority`, `--size`, `--status` in a single call.

**ensure-fields notes**: Idempotent — safe to run multiple times. For each required field:
existing fields with all required options are left untouched (reported as `already`);
missing options are added to existing SINGLE_SELECT fields via `updateProjectV2Field` which
replaces the full option set (existing items retain their values). Missing fields are created
via `createProjectV2Field`. JSON output includes `created`, `updated`, `already` arrays and
a `field_ids` map (field name → GraphQL node ID) so consuming skills can extract IDs without
a separate query. Owner type defaults to `org`; pass `--owner-type user` for personal projects.

**View layouts**: `board`, `table`, `roadmap`

**view-create notes**: Uses REST `POST /orgs/{org}/projectsV2/{number}/views` (or
`/users/{user}/...` for user-owned projects) with required header
`X-GitHub-Api-Version: 2026-03-10`. The `--filter` flag sets a server-side filter
query (e.g., `status:Ready is:open`). JSON output includes `id`, `name`, `layout`,
and `status: "created"`.

### Repository Label Operations

```bash
# List all labels for a repository (first 100, GraphQL)
nightgauge label list [--owner ORG] [--repo REPO] [--json]

# Create a label (idempotent — returns existing label if name matches)
nightgauge label create --name "priority:critical" --color ff0000 \
  [--description "..."] [--owner ORG] [--repo REPO] [--json]

# Create the labels the pipeline itself READS (idempotent, no-op when present)
nightgauge label ensure [--owner ORG] [--repo REPO] [--json]

# Rename a label in place, preserving its issue associations (idempotent)
nightgauge label rename --name "area:vscode" --new-name "component:vscode" \
  [--color 7057ff] [--description "..."] [--owner ORG] [--repo REPO] [--json]

# Delete a label by node ID
nightgauge label delete --label-id <node-id> [--owner ORG] [--repo REPO] [--json]
```

**`label ensure` and the required-label registry (#993)**: `ensure` provisions
`github.RequiredLabels` (`internal/github/required_labels.go`) — the labels the
Go layer makes control-flow decisions on, as distinct from the wider taxonomy
the `nightgauge-repo-init` skill creates for humans:

| Label                   | What breaks without it                                                                 |
| ----------------------- | -------------------------------------------------------------------------------------- |
| `pipeline:refined`      | `MarkRefined` hard-errors, so refinement cannot record completion — see below          |
| `auto-process`          | The opt-in trigger cannot be applied, so no issue reaches Ready on the refinement path |
| `type:epic`             | Epics are not excluded from refinement candidacy                                       |
| `owner-action`          | The default dispatch exclusion is inert, so human-only work gets dispatched            |
| `approved:architecture` | The architecture gate cannot be satisfied by the label mechanism its own docs describe |

**A missing label does not degrade gracefully, which is why this verb is
deterministic and the skill is not.** Refinement candidacy is re-derived every
cycle from live GitHub labels, and the query excludes issues that CARRY
`pipeline:refined`. A label absent from the repository can never be present, so
the exclusion is inert, every open issue stays a permanent candidate, and each
one has its body rewritten again on every cycle — bounded only by the hourly
safety rail, unbounded in time. Provisioning previously lived only in an LLM
skill step with no gate confirming it ran.

`ensure` lists once and creates only the gaps, so re-running it issues zero
mutations. It never modifies an existing label: `Create` matches by name, so a
repo whose `type:epic` is a different colour keeps its colour.

The refinement loop preflights the same registry per repo and **skips a repo
that is missing any of it**, raising an Action Center card naming the labels and
the command to fix them, rather than dispatching model work that cannot be
recorded.

**label create notes**: `--color` is a hex string without `#` (e.g., `ff0000`);
defaults to `cccccc` if omitted. All label operations use GraphQL — no `gh` CLI
required. JSON output from `label list` is an array of `{id, name, description, color}`
objects.

**label rename notes**: `rename` is the ONLY non-destructive way to change a
label's name. It issues GraphQL `updateLabel`, which mutates the existing node,
so the label keeps its ID and every issue and pull request carrying it stays
labelled. **Do not use `delete` + `create` to rename** — that yields a
same-named label with a _new_ node ID and silently strips the label from every
issue it was on. Renaming the seven `area:*` labels on this repository to
`component:*` moved 249 issues' labels with zero relabelling for exactly this
reason.

`--color` and `--description` are optional and leave the current value
untouched when omitted (they are sent only when set, so an omitted
`--description` cannot blank an existing one). The verb is idempotent: a rename
that already applied succeeds without mutating, so a partially-applied batch is
safe to re-run. Renaming onto an existing label name is refused rather than
merged — merging is a lossy relabel-then-delete operation this verb
deliberately does not perform.

### Repository Operations

```bash
# Fetch repository settings (allow_auto_merge and full_name)
nightgauge repo settings --owner ORG --repo REPO [--json]

# Disable allow_auto_merge to restore exclusive pipeline merge control
nightgauge repo disable-auto-merge --owner ORG --repo REPO [--force] [--json]

# Gate: exit non-zero when allow_auto_merge is enabled
nightgauge repo check-auto-merge --owner ORG --repo REPO [--json]
```

**check-auto-merge notes**: Mirrors the `*-gate check` exit-code contract — `0`
on ALLOW (auto-merge disabled), `1` on BLOCK (auto-merge enabled), with the
remediation hint pointing at `repo disable-auto-merge` rendered to stderr. Used
by `pr-create` Phase 0.5 to guard PR creation. JSON output shape:
`{allowed, allow_auto_merge, repository, reason}`. The verb deliberately mirrors
`repo settings` semantics — it does not model branch protection rules.

**disable-auto-merge notes**: Issues `PATCH /repos/{owner}/{repo}` with
`{"allow_auto_merge": false}`. Without `--force`, prompts for confirmation on
stdin; in CI/automation pass `--force`.

### Issue Operations

```bash
# View issue with sub-issues and blocking relationships
nightgauge issue view <number> [--owner ORG] [--repo REPO] [--json]

# List issues, optionally filtered by epic or search query
nightgauge issue list [--epic <number>] [--search "<keywords>"] [--limit N] \
  [--owner ORG] [--repo REPO] [--json]
# --epic reads every sub-issue, the subIssues connection to its last page, or
# exits non-zero; it never prints part of the list as the whole. Skills and
# the extension read sub-issue lists through it (#1701). JSON: {epicNodeId,
# number, title, repo, subIssues: [{nodeId, number, title, state, repo,
# labels}] (null when there are none), total, closed, open, percentComplete}

# Create issue.
# --labels takes label NAMES, comma-separated. The command resolves them to
# node IDs itself (#1214) and fails before creating anything if a name does not
# exist on the repository, so an issue is never left half-labelled. The same
# holds for `issue create-sub`, `forge issue create`, and
# `forge label add`/`remove`.
# The issue is added to the repository's board with --status (default Backlog,
# the intake column); --project N picks the board, --project 0 leaves it off
# every board. --refined applies pipeline:refined for a body that already has
# acceptance criteria. Every reason the scheduler would not dispatch the issue
# is printed to stderr with the command that clears it (#3278); --json adds
# project, status, board_error and dispatch_skip_reasons[{code,detail,remedy}].
nightgauge issue create --title "..." --body "..." --labels "type:feature" [--status ready] [--refined] [--project N]

# Close issue
# Note: pr-merge SKILL.md verifies close completion via `gh issue view` query
# after this command runs. If the issue remains OPEN within 10s, the pipeline
# halts with: "Issue #N was not closed after merge — run: gh issue close N --reason completed"
nightgauge issue close <number> [--owner ORG] [--repo REPO]

# Report a pending partial-delivery remainder (#3089): the newest trusted
# <!-- nightgauge:partial-delivery pr=N --> comment and its listed criteria,
# unless a PR that closes the issue merged after it. `pending` is the remainder
# reconciled with the issue body: false, with no context file written, when every
# listed criterion was ticked or removed; the daemon's close-refused card reads it
# the same way (#3719). Exit 0 on a read
# (pending or not), 2 when the read failed. The verify-and-close early exit
# refuses to close while `pending` is true or the read fails. --write-context
# also writes the reconciled remainder to partial-delivery-{N}.json (removed when
# nothing is pending or the read fails), the record both paths splice into the
# planning context as `partial_delivery`; --json carries it too (#3163).
# The comment also lists the criteria its PR met under `Met by this PR:`;
# post-merge drops those from later remainders (#3318). The remainder is split
# into `Remaining acceptance criteria:` and `Not verifiable by the pipeline:`
# (#3362); this verb reports both together as the remaining list.
nightgauge issue partial-delivery <number> [--owner ORG] [--repo REPO] [--json] [--write-context]

# Print the feature-dev prompt block for an operator-revised plan (#3163),
# rendered from this clone's planning-{N}.json (`operator_steer`, and the binding
# rule when `revision_reasons` has an `operator-origin:` entry). Local only;
# prints nothing when the plan carries neither.
nightgauge issue operator-revision <number>

# Decide what a zero-change feature-dev means on a partial-delivery re-run
# (#3163), as JSON: "relap" (re-dispatch once with `steer`), "dispute" (end as
# the named PLAN_REVISION_NEEDED dispute), "close" (every remaining criterion is
# met on the earlier PR's merged diff, #3423), "book" (end
# not_pipeline_actionable, with the unmet list) or "not_scoped". The remainder
# is re-judged from partial-delivery-{N}.json's criteria and merge_sha against
# `<merge>^1..<merge>`: only a preservation or a removal can be met, and anything
# undecidable is unmet. `remainder` carries each criterion's verdict. Reads
# planning-{N}.json, dev-{N}.json and partial-delivery-{N}.json; local only
# unless --apply-close, which on "close" posts the evidence comment, ticks the
# met boxes, closes the issue as completed and moves its board row to Done
# ("applied": true). A failed close turns the action into "book". So does a
# held close (#3510): an issue whose Delivery order says refs, or whose body
# could not be read, is left untouched, "applied" stays false and "close.held"
# is "delivery_order_refs" or "issue_body_unread". An unresolved
# board is reported as "board_error". Every action but "not_scoped" carries
# the re-judged criteria as "remainder", "relap" included (#3487).
nightgauge issue partial-noop <number> --pr <N> [--criteria <count>] [--relapped] \
  [--apply-close --repo OWNER/REPO]

# Edit issue body (full replacement or append)
nightgauge issue edit <number> --body "new full body" [--owner ORG] [--repo REPO] [--json]
nightgauge issue edit <number> --append-body "\n\nappended text" [--owner ORG] [--repo REPO] [--json]

# Create sub-issue under a parent epic
nightgauge issue create-sub <parent-number> "<title>" "<body>"
#   --blocked-by    Comma-separated blocker issue numbers (e.g. --blocked-by 280,290).
#                   Native blockedBy is the relationship to create. Body lines
#                   ("Depends on: #N", "Blocked by #N", "## Dependencies") are
#                   honoured too, by the pickup gate and the dispatcher, so a
#                   stale one holds the issue until removed or marked ⏸️.
#                   Default: none.
#   --depends-on    Semantic alias for --blocked-by. Creates addBlockedBy relationships.
#                   Both flags can be used simultaneously; their blocker lists are merged.
#   --wave          Wave number (integer). Embeds "(Wave N)" annotation in the issue body.
#                   Use with output from `epic plan-waves` to annotate execution order.

# Link an existing issue as a sub-issue of a parent epic
nightgauge issue link-sub <parent-number> <child-number>

# Add blocking relationship (blocker blocks blocked). The blocked issue is a
# number in --repo; the blocker is a number in --repo, owner/repo#N, repo#N
# (a workspace repository's short name, else repo under --owner) or an issue URL
nightgauge issue add-blocked-by <blocked-number> <blocker>
nightgauge issue add-blocked-by 692 acme/api#1253 --repo web

# Remove blocking relationship (the blocker takes the same forms)
nightgauge issue remove-blocked-by <blocked-number> <blocker>

# Sync labels from issue metadata
nightgauge issue sync-labels <number> [--owner ORG] [--repo REPO]

# Derive pipeline routing decision (label/board fields → route, complexity, skip stages)
# Wraps the canonical routing.Derive() pure function so issue-pickup and
# feature-planning consume one algorithm instead of duplicated shell prose.
# Audit reference: docs/SKILL_DETERMINISM_AUDIT.md row B4.
nightgauge issue route <number> [--owner ORG] [--repo REPO] [--project N] [--json] \
  [--size XS|S|M|L|XL] [--priority P0|P1|P2|P3] \
  [--type feature|bug|docs|refactor|chore|verification|spike]
```

When `--json` is set the verb emits:

```json
{
  "change_type": "code",
  "change_type_evidence": "label:type:feature",
  "task_type": "feature",
  "complexity_score": 3,
  "suggested_route": "standard",
  "skip_stages": [],
  "foundation_task": false,
  "documentation_scope": "standard",
  "rationale": "Standard path: M size, code change, complexity 3, high priority. Full pipeline execution.",
  "effective_size": "M",
  "size_source": "board",
  "effective_priority": "high"
}
```

`size_source` says where `effective_size` came from: `foundation`, `board`,
`label`, `planner` or `default`. `default` means nothing named a size and the
verb assumed M, so the complexity, route and documentation scope were derived
from that assumption; the rationale then reads "M size assumed" instead of
"M size". An issue with no size still routes as M at pickup. The scheduler
re-derives the routing once feature-planning has assessed a size (see
[CONFIGURATION.md § Routing by cost per closed issue](CONFIGURATION.md#routing-by-cost-per-closed-issue)).

Offline mode — pass issue number `0` plus all of `--size`, `--priority`,
`--type` to derive a decision without touching GitHub. Useful for tests and
CI plumbing checks:

```bash
nightgauge issue route 0 --size M --priority P1 --type feature --json
```

```bash
# Infer type:* label from issue title/body/labels (consolidates the keyword
# rules previously duplicated across backlog-preflight Phase 4 and issue-refine
# Phase 2.1). Source priority: existing type:* label > body keywords > title
# keywords > default (type:feature).
# Audit reference: docs/SKILL_DETERMINISM_AUDIT.md row B12.
nightgauge issue infer-type <number> [--owner ORG] [--repo REPO] [--json] \
  [--apply] [--apply-default] \
  [--title "..."] [--body "..."] [--labels "type:bug,priority:high"]
```

When `--json` is set the verb emits:

```json
{
  "number": 3070,
  "type": "type:feature",
  "source": "label",
  "applied": false
}
```

`source` is one of `label` (an explicit `type:*` label was present),
`keyword` (matched a token in the title or body), or `default` (fallback to
`type:feature` when nothing matched). `--apply` adds the inferred label;
when `source == "default"` the apply step is skipped unless `--apply-default`
is also passed (the safety opt-in mirrors the "Confirm before applying"
guidance in the consumer SKILL.md).

Offline mode — pass issue number `0` plus at least one of `--title`,
`--body`, or `--labels` to classify without touching GitHub. Useful for
tests and CI plumbing checks:

```bash
nightgauge issue infer-type 0 --title "fix crash on startup" --json
# → {"number":0,"type":"type:bug","source":"keyword","applied":false}
```

````bash
# Parse Markdown acceptance-criteria checkboxes from an issue body and
# return a deterministic verdict (replaces the inline shell parser in
# feature-validate Phase 0.6.2). Lines inside fenced code blocks (``` or
# ~~~) are ignored, and checkbox detection is anchored to start-of-line —
# this removes false positives from technical_notes YAML examples and
# substring-in-prose mentions that the prior shell version counted.
# Audit reference: docs/SKILL_DETERMINISM_AUDIT.md row B14.
nightgauge issue ac-check <number> [--owner ORG] [--repo REPO] [--json] \
  [--body "..."]
````

When `--json` is set the verb emits:

```json
{
  "v": 1,
  "number": 3072,
  "status": "passed",
  "checked_count": 3,
  "unchecked_count": 0,
  "total": 3
}
```

`status` is one of `passed` (all top-level checkboxes checked), `failed`
(at least one unchecked), or `not_applicable` (body contains no top-level
checkboxes). The verb itself always exits `0` on a successful parse —
gating is the **caller's** job (parity with `issue infer-type`). The
`v` field locks the JSON shape at v1; bump only on breaking changes.

Offline mode — pass issue number `0` plus `--body` to parse without
touching GitHub. Useful for tests and CI plumbing checks:

```bash
nightgauge issue ac-check 0 --body "- [x] one\n- [ ] two" --json
# → {"v":1,"number":0,"status":"failed","checked_count":1,"unchecked_count":1,"total":2}
```

#### `issue ac-mark` — the write half of the AC gate (#1233)

`ac-check` returns a verdict. Until #1233 **nothing could act on it**: no skill
wrote `- [x]`, no stage edited an issue body, and the gate's own failure message
instructed a human who is not there. A `type:docs` issue whose author did not
pre-tick its own acceptance criteria could never pass `feature-validate`, and
retry re-ran the stage into the same wall at full cost.

```bash
# List the criteria (index, text, checked) without writing anything.
nightgauge issue ac-mark <number> --list [--json]

# Tick specific criteria by 1-based index, and write the body back.
nightgauge issue ac-mark <number> --check 1 --check 3 [--json]

# Offline: rewrite a body and print it, never sending an edit.
nightgauge issue ac-mark 0 --body "- [ ] a\n- [ ] b" --check 1 --json
```

Indices are the same 1-based positions `ac-check` counts — both verbs share one
traversal (`acparse.List`), so an index means the same criterion to each. Without
that, a caller could mark a line the gate was not counting.

The verb is deliberately **dumb about judgement**. It ticks exactly the indices
it is given:

- **Only the box changes.** Bullet, indentation, criterion text and line
  terminator are preserved byte-for-byte. An issue body is a human artefact, and
  a verb that reflows it while ticking a box will not be trusted with write
  access.
- **Idempotent.** An already-checked index is reported under `already_checked`
  and changes nothing — a caller counting changes to decide whether to push an
  edit will not push an empty one forever.
- **An unknown index is an error**, not a silent skip. Folding a miscount into
  success is how a gate comes to believe a criterion nobody marked.
- **Fenced code blocks and mid-prose `- [ ]` mentions are never touched**, the
  same exclusions `ac-check` applies.

**Deciding what to mark is the caller's job, and must be evidence-backed.**
`feature-validate` Step 0.6.2b enumerates the unchecked criteria, evaluates each
against the stage's actual diff, records a per-criterion verdict with evidence,
and passes back only the indices it can substantiate. Criteria it cannot
substantiate stay unchecked and still fail the gate, which is the correct
outcome — a stage that ticked every box because it reached that phase would be
the `vacuous-assertion` / `self-granted-exemption` defect the gate exists to
catch.

### Epic Operations

```bash
# Check epic AC completion (returns JSON with status, checked_count, unchecked_count)
nightgauge epic check-completion <epic-number> [--json]

# Validate epic structure: circular blockers and stale blockers
nightgauge epic validate <epic-number> [--owner ORG] [--repo REPO] [--json]
# JSON output schema: { "epicNumber": N, "title": "...", "repo": "...",
#   "totalSubIssues": N, "checkedSubIssues": N, "failedSubIssues": N, "valid": true|false,
#   "gaps": [{ "subIssueNumber": N, "subIssueRepo": "owner/name", "subIssueTitle": "...",
#              "gapType": "circular_blocker"|"stale_blocker",
#              "blockerNumber": N, "blockerRepo": "owner/name", "detail": "..." }],
#   "failures": [{ "subIssueNumber": N, "subIssueRepo": "owner/name", "subIssueTitle": "...",
#                  "error": "..." }] }
# subIssueRepo / blockerRepo: where each number lives; a cross-repo epic's
# sub-issues and their blockers can be in several repositories.
# totalSubIssues: sub-issues the epic lists; checkedSubIssues: those read and
# checked; failedSubIssues: those that could not be read (or whose blocker list
# could not be read whole), each named in failures. valid is true only when
# every sub-issue was checked and none has a gap.
# Exit codes: 0 = every sub-issue checked (gaps reported in JSON/stdout);
# non-zero = a sub-issue could not be checked (the result is still printed), or
# the epic could not be read

# Assess epic sub-issues for batch vs sequential strategy
nightgauge epic assess <epic-number> [--owner ORG] [--repo REPO] [--json]
# JSON output schema: { "strategy": "sequential|parallel|mixed", "reasoning": "...",
#   "estimatedCostUsd": 0.0, "estimatedMinutes": 0.0,
#   "issues": [{ "issueNumber": N, "complexityScore": N, "recommendedModel": "...",
#                "estimatedCostUsd": 0.0, "hasDependencies": false }] }
# Fetches each open sub-issue individually, in its own repository, for body+labels;
# closed sub-issues are skipped. A sub-issue that cannot be read fails the command.

# Detect lifecycle issues: stale epics, board status drift, orphaned issues, stale blockers
nightgauge epic check-lifecycle <epic-number> [--owner ORG] [--repo REPO] [--project N] [--json]
nightgauge epic check-lifecycle --sweep [--owner ORG] [--repo REPO] [--project N] [--json]
# Single-epic: runs a full audit, then scopes results to findings for <epic-number> only.
# --sweep: returns findings for all open epics and issues in the repo.
# JSON output schema (LifecycleAuditResult):
#   { "dimension": "epic-lifecycle", "repo": "owner/name", "run_at": "...", "fix_mode": false,
#     "findings": [{ "category": "STALE_EPIC|BOARD_STATUS_DRIFT|PREMATURE_DONE|ORPHANED_ISSUE|STALE_BLOCKER",
#                    "severity": "high|medium|low", "issue_number": N, "issue_title": "...",
#                    "issue_state": "OPEN|CLOSED", "board_status": "...", "detail": "...",
#                    "fixed": false, "fix_error": "..." }],
#     "summary": { "total": N, "stale_epics": N, "status_drift": N, "premature_done": N,
#                  "orphaned": N, "stale_blocker": N, "fixed": N, "errors": N } }
# Flags: --project (default 5) sets the project board number for board lookups.
# Note: fix mode is not exposed on this command; use audit lifecycle --fix for auto-remediation.
#
# ORPHANED_ISSUE — the board-membership invariant
# The autonomous scheduler only ever considers items that are ON a project board.
# An open issue that is on no board is therefore never dispatched, never counted
# in a rejection reason, and never reported anywhere else: it is simply invisible.
# ORPHANED_ISSUE is the only check that surfaces it.
#
# Board membership is matched on (owner, repo, number) — never on the number
# alone. A single project board routinely serves every repo in a workspace, so
# bare numbers collide across it: keying on the number let a sibling repo's
# issue #142 satisfy the lookup for <this-repo>#142 and the audit reported clean.
# Measured on real multi-repo boards, that masked roughly half of all true
# orphans — and up to two thirds on the board with the most repos sharing it.
#
# There is deliberately no auto-fix. Placing an issue on a board also decides
# WHICH board (multi-repo routing) and at which Status — and a wrong Status makes
# the issue immediately dispatchable. Both are triage decisions, so the finding
# is reported and left to the operator or to `nightgauge project add`.

# Group sub-issues into parallel execution waves based on blockedBy relationships
nightgauge epic plan-waves --sub-issues <N,M,...> [--owner ORG] [--repo REPO] [--json]
# Fetches each listed issue, reads native blockedBy relationships, and runs topological
# sort (Kahn's algorithm) to assign wave numbers. Issues with no internal dependencies
# land in wave 0; issues blocked by wave-0 work land in wave 1, etc.
# An issue that cannot be read, or whose blockedBy list cannot be read whole, fails the
# command: no plan is printed without it.
#
# Deterministic file-overlap serialization (always-on): each issue's predicted
# target files are extracted from its body, and any two SAME-WAVE issues that share
# a top-level EXACT target file are auto-serialized by injecting a blockedBy edge
# (the later issue number depends on the earlier) BEFORE waves are computed — so a
# guaranteed merge conflict (two parallel PRs owning one file) is prevented at
# authoring time. Each injected serialization is reported as an error-severity entry
# in "conflicts". Directory-only overlaps (different files, same dir) are NOT
# serialized — they stay parallel and surface as warning-severity conflicts.
#
# Human-readable output prints, after the waves, one line per injected edge:
#   Serialized #144 after #143 — shared target file lib/pages/journal_entry_page.dart
# The issue-create skill (Phase 3.5) MUST apply every injected edge via
# `nightgauge issue add-blocked-by <later> <earlier>` — the sequencing is computed
# deterministically here, not left to author judgment.
#
# Issues and blockers are keyed by owner/repo#N, so same-numbered issues in two
# repositories never collide. A blocker outside the listed issues (usually in another
# repository) creates no wave edge and is reported, never dropped (#2573):
#   External blocker: acme/web#10 is blocked by acme/api#7 (OPEN)
# An issue it blocks is not dispatchable until it closes, whatever its wave.
#
# JSON output schema: { "subIssueCount": N,
#   "waves": [{ "waveIndex": 0, "issues": [{ "number": N, "title": "...", "files": [...] }] }],
#   "conflicts": [{ "path": "lib/.../page.dart", "issues": [143, 144], "severity": "error" }],
#   "externalBlockers": [{ "issue": "acme/web#10", "blocker": "acme/api#7", "state": "OPEN" }] }
# Determinism audit: SKILL_DETERMINISM_AUDIT.md row B23
```

`add-blocked-by` also enforces a parent-epic guard: it rejects the relationship
when the blocker is the parent epic of the blocked issue, preventing circular
dependencies at the source. The parent is matched in its own repository: when
the epic lives in another repository, an issue that only shares its number is
a legitimate blocker (#2369). `epic validate`'s `circular_blocker` check and
the scheduler's circular-parent auto-fix match the same way.

#### Epic close integrates the epic branch first

Every path that closes an epic — `nightgauge epic complete`,
`nightgauge epic auto-close`, `nightgauge hook post-merge`,
`nightgauge project reconcile`, and the scheduler's post-merge check and
backstop sweep — runs one integration step before it closes (#2560):

1. Find `epic/<N>-*` in the epic repository's own checkout. No branch, or a
   branch already contained in `main`, closes the epic (the branch is cleaned up).
2. Merge `origin/main` into the epic branch in a temporary worktree. The branch
   is shared history, so it is merged rather than rebased. Conflicts confined to
   files named `CHANGELOG.md` are resolved by union (`main`'s lines, then the
   epic's lines `main` lacks), provided both sides still have the file. Any other
   conflict, including a `CHANGELOG.md` deleted on one side and edited on the
   other, aborts and pushes nothing.
3. Create or reuse the epic→`main` PR and merge it, through the merge queue when
   the base requires one. The queue's merge method then applies.

The epic closes only after step 1 or a merged PR. Otherwise it stays open, gets
a comment naming the outcome (`conflict`, `ci_failed`, `pending`,
`no_checkout`, `error`) and any conflicting files, and the JSON result carries
an `integration` object. The scheduler raises an `epic-integration` Action
Center card for a blocked integration and retracts it when the epic closes. A
CLI run integrates only an epic of the current checkout's origin repository.

### Git Operations

```bash
# Create a feature branch (handles epic detection, lazy epic branch creation)
#
# Two invocation modes:
#   1. Positional name — caller pre-computes the branch name:
#        nightgauge git branch-create feat/123-my-feature [--json]
#   2. --issue N — binary fetches the issue, derives the prefix from labels
#      (bug→fix/, documentation/docs→docs/, refactor→refactor/, test→test/,
#      chore/maintenance→chore/, default feat/), and the slug from the title:
#        nightgauge git branch-create --issue 123 [--json]
#
# `--issue` and a positional name are mutually exclusive.
nightgauge git branch-create [<branch-name> | --issue N] [--json]
```

**An epic branch belongs to its epic's repository (#2377).** A sub-issue whose
parent epic lives in the same repository is based on `epic/<N>-<slug>`, which is
created from the default branch when absent, and `--json` reports `parent_issue`
and `epic_branch`. A parent in another repository leaves both `null` and the
branch is based on the default branch: `epic/<N>-*` here would be the branch of
this repository's own `#N`. See
[MULTI_REPO_WORKSPACE.md](MULTI_REPO_WORKSPACE.md#epic-branches-in-a-cross-repo-epic-2377).

**The git service is common-dir aware, and must stay that way (#535).** Every
pipeline stage runs inside a linked worktree, where `.git` is a file pointing at
`<common>/worktrees/<name>` — a directory holding only HEAD, index, logs and a
private `refs/`. It has no objects, no config and no `refs/remotes`. Every
operation in `internal/git` runs the `git` CLI, which resolves the common dir
itself, so `DefaultBranch`, `RemoteRepoSlug`, `ResetPipeline`, `AbortPipeline`,
`Status`, `Commit`, `Log` and `Diff` read the repository's real history from
inside a worktree.

**`NewService` opens a repository root and nothing else, because write
containment depends on it**, not because callers always pass a repository root —
they do not (`openGitService` passes `os.Getwd()`, `getGitRoot` passes `"."`).
`git` walks up to the nearest enclosing repository, so a ghost or stale worktree
directory such as `<repo>/.worktrees/issue-999`, left behind when a run's
worktree was removed, would resolve to the enclosing primary checkout, and every
mutation aimed at the dead worktree would land in the operator's own tree — the
escape [write containment](MULTI_REPO_WORKSPACE.md#write-containment-issue-129)
exists to prevent. `NewService` therefore requires `git rev-parse
--show-toplevel` to be the path it was given (or the path to be a bare
repository's root). Negative tests in `internal/git/service_test.go` pin that.

**Every ref write is a SHARED-STORE write, and `ResetLocalBranchToRemote` is
guarded accordingly (#1499).** Branch refs live in the common dir, so a ref
write lands in the repository's shared ref store no matter which worktree the
caller sits in, and can move a branch the **primary** checkout has out. Writing
only the ref leaves that checkout's HEAD ahead of its own tree, and `git status`
reports every path the two commits differ in as a staged change nothing wrote —
which is what read as fresh dirt to three concurrent slots' write-containment
baselines on 2026-09-06 and killed all three, in three repositories that had
nothing to do with it. `ResetLocalBranchToRemote` refuses `main`/`master`
outright, refuses with `*BranchHeldByWorktreeError` (writing nothing) when
another worktree holds the branch, goes through `git reset --hard` — moving ref
and tree together — when the caller's own checkout is the holder, and otherwise
moves the ref with `git update-ref`. Occupancy comes from
`git worktree list --porcelain`, which answers for the whole repository from any
member. `nightgauge git branch-create <name>` takes `<name>` as an unvalidated
positional argument and was the one command that could aim this at a default
branch.

**The git service runs `git` for reads and mutations alike (#3192).** The
mutations moved first, because `git` enforces safety rules an in-process
implementation did not: it refuses to move HEAD before discovering the tree is
dirty, to check out a branch a sibling worktree holds, or to delete a branch
another worktree sits on, and its reset and clean honour `.gitignore` and
`.git/info/exclude`. The reads followed so the release CLI no longer links
go-git, whose SSH, OpenPGP and SHA-1 code dominated what antivirus heuristics
flagged on the Linux binary (see
[RELEASE_BINARIES.md](RELEASE_BINARIES.md)). `git` on `PATH` is therefore a hard
requirement of every `nightgauge git` command and IPC `git.*` method.

### Pushing a PR Branch Without Force (Issue #2699)

```bash
nightgauge git push-branch [--json]
```

Pushes the current branch with `git push origin HEAD:refs/heads/<branch>` and
never forces. When the push is rejected as non-fast-forward, it checks whether
the fork is self-inflicted: a three-way merge of origin's tip into the local tip
is conflict-free and yields the local tree unchanged, whether or not origin's
commits include merges. That is the shape a rebased PR branch leaves. The
check compares content, not `git patch-id`, because a rebase that rewrites a
hunk's context lines changes its patch-id. The verb then writes a commit with
origin's tip as its first parent, the local tip as its second, and the local
tree unchanged, moves the branch to it, and pushes again without force. One
shape is resynced instead (#3125): when origin's only new commit is the merge
queue's reword of the branch's WIP-preservation commit (same parent and tree,
`Nightgauge-WIP:` trailer dropped), the branch moves onto that reword and any
later local commits are replayed onto it with their trees unchanged, so the WIP
commit does not return to the PR; `<new>` can then equal origin's tip. Only a
sole-WIP collapse has that shape: a collapsed multi-commit PR (#3124) takes the
ordinary recovery path. If that
push fails, the branch moves back to the original local tip. Protected branches
(`main`, `master`, `develop`, `epic/*`) are never reconciled. The check uses
`git merge-tree --write-tree`, so recovery needs git 2.38 or later; on an older
git a rejected push exits 3 with outcome `unreconciled`. A criss-cross history
(more than one merge base) is a fork even when the trees match.

| Exit | Meaning                                                                                            |
| ---- | -------------------------------------------------------------------------------------------------- |
| 0    | Pushed. A recovery prints `[self-fork-recovered] origin/<b> <old>..<new>` (stderr under `--json`). |
| 1    | A failure that was not a rejection; git's stderr is passed through. Origin is untouched.           |
| 3    | A rejected push that was not reconciled: `[branch-forked] PUSH REJECTED: …`. Origin is untouched.  |

Exit 3 has two `--json` outcomes. `forked` is a genuine fork, listing the
origin-only SHAs, or a recovery push that lost a race with origin. `unreconciled`
means the check could not run or declined, so whether origin carries work is
unknown.

The scheduler's branch-fork pre-flight applies the same recovery before it
blocks a stage. A run that still ends `branch_forked` has its local tip pinned
at `refs/nightgauge/stranded/<issue>` before worktree and branch cleanup. The
ref is outside `refs/heads/`, so cleanup and `git gc` keep it, and the Action
Center card names the ref and the SHA.

### Worktree Reclamation (Issue #110)

Worktree removal has two halves. The **inline** half runs when a run finishes.
The **reconcile** half catches what inline cleanup structurally cannot: a run
swept mid-flight (window reload, crash, kill) never reaches its cleanup step, so
its worktree outlives the merge that retired its branch. The reconcile pass is
folded into the autonomous reconcile cycle — poll-on-reconcile, no new cron —
and is also exposed for manual/CI invocation:

```bash
# Reclaim pipeline worktrees whose branch already landed on the default branch.
# Default scope is EVERY repo root in the workspace; --workdir narrows it to one.
nightgauge worktree sweep [--workdir <repo>] [--default-branch main] [--dry-run] [--json]
```

**Those two are the only entry points** (#403). A plain scheduler no longer
sweeps at construction: `NewScheduler` → `loadQueue` is how every `nightgauge
queue …` invocation and the promote gates build a Scheduler, and a constructor
must not remove directories on behalf of a process that cannot see any other
process's in-flight runs. **Construction removes no worktree, container, volume
or branch, and never touches a live run's state** (#410 closed the compose half
#403 left behind; see
[Compose Orphan Reconciliation](#compose-orphan-reconciliation-issue-3050)).

What construction **does** still write, stated precisely because a banner that
over-claims is how the next side effect slips in: the crash-recovery path
synthesizes a terminal-failure `RunRecord`, pauses and persists
`queue-state.json`, and removes `current-run.json` from the checkout's directory
(`nightgauge layout path checkout`) — all
gated on `runstate.ProcessAlive(sidecar.PID)`, so it only ever happens for a run
whose process is **gone**. A live run is left entirely alone (no record, no pause,
no removal): that sidecar is the TypeScript side's index into the run, and
`nightgauge queue list` in a second terminal used to destroy it, invent a terminal
record for a run that was still executing, and pause the queue (#410).

**The CLI sweep covers the whole workspace by default** (#410). A run's worktree
is created in its **target** repo (#229), so a sweep rooted only at the
invocation directory is blind to every cross-repo run's leftovers — the
population that accumulates fastest, since nobody remembers to re-run the command
once per sibling repo. Roots come from `config.WorkspaceRepoRoots` (the resolver
`doctor` already walks); zero resolved roots is an error, not an empty sweep.
`--workdir` is the explicit single-root override and never reaches a sibling.

**Every root is canonicalized to its repository's main checkout first**
(`config.MainCheckoutRoot`), `--workdir` included, and deduped afterwards. A root
is used for two different things and a linked worktree is only correct for one of
them: `git worktree list` run from a worktree enumerates the whole repository,
while the worktree's own in-tree `.nightgauge/pipeline` directory — where run
state lived before ADR-024 § 7 — existed (its `.gitkeep` was tracked) and was
always empty. Un-canonicalized, a
bare `nightgauge worktree sweep` from inside any pipeline worktree — which is
where every stage runs — read a determined "no runs in flight", with no error and
no warning, and then ran `git worktree remove --force` across every worktree of
the repository including a live run's. The dogfood shape made it worse: the git
toplevel of cwd sorts before the manifest entries, so the same repository was
swept twice and the blind pass ran first. A root that resolves to no main checkout
(not a git work tree, or bare) is reported in `skippedRoots` with reason
`not-a-git-repo` and never swept.

Each reclaim reports the **door** that authorized it, because the sweep has two
reclaim rules and only one of them compares anything (#410):

| Door                      | What authorized the removal                                                                                                                                                                                                             |
| ------------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `content-merged`          | Path-restricted tip-vs-tip of the branch's own files was empty (or a wired merged-PR lookup found the tip contained in the merged PR's head — SHA-equal, or one of the head commit's own parents). Never a bare full-tree two-dot diff. |
| `default-branch-checkout` | A clean pipeline worktree parked **on** the default branch. **No content comparison happens or can**; the branch is preserved.                                                                                                          |

Before #410 both doors logged "content already on `<base>`", so the only
operator-visible record of the more destructive removal asserted a check that
never ran.

**Merged-ness is a content check, not an ancestry check.** A squash merge leaves
the branch tip a non-ancestor of the default branch, so `git merge-base
--is-ancestor` reports a false negative for every merged branch. A full-tree
two-dot `git diff --stat origin/<default>..<branch>` is also wrong: after
`gh pr update-branch` the branch carries a merge commit from main, and after
squash `origin/main` is a new commit, so the trees diverge on files the branch
never touched ([GIT_WORKFLOW.md § After Merge](GIT_WORKFLOW.md#after-merge)).
The sweep's `content-merged` door is the same algorithm as
`scripts/branch-merged-check.sh`:

1. Ancestor fast-path (`merge-base --is-ancestor branch base`) — cheap
   positive; squash-merged tips skip this.
2. File list: `git diff --name-only -z base...branch` (the branch's own
   files). Empty list + not an ancestor is UNKNOWN (not merged) — fail-closed.
3. Content: `git diff --stat base branch -- <files…>` with files as separate
   argv (never one shell word). Empty stat means merged.
4. Optional fail-open second door: when a `MergedPRLookup` is wired and it
   reports the merged PR's head commit CONTAINS the branch tip (head SHA
   equals the tip, or the tip is one of the head commit's own parents),
   residual on those files is "base moved on", not unmerged work. The parent
   case is decisive for a branch that was also `gh pr update-branch`'d before
   its squash merge (#593): update-branch creates a merge commit on the PR's
   REMOTE head whose parents are `[previous branch tip, base at merge
time]`, and that commit is never fetched into the local branch ref the
   sweep reads — a content diff of the stale local tip against a base that
   has since evolved the SAME files the branch touched reads as unmerged even
   though the branch fully landed. Missing auth / no PR / no containment
   leaves the branch unmerged. The CLI does not wire this lookup today.

**The sweep fetches `origin/<default>` once at the start of
`SweepMergedWorktrees`.** Fetch is a side effect and stays out of
`mergedIntoBase` so the merge test remains unit-testable against fixture refs.
On fetch failure the result's `baseRefFetchError` is set and classification
continues against the existing local ref — a stale `origin/main` must never
silently report every just-merged branch as `unmerged-content`.

A worktree is reclaimed only when **all** of these hold; every skip is reported
with its reason:

| Guard                                          | Skip reason             |
| ---------------------------------------------- | ----------------------- |
| Not the primary checkout                       | `primary-checkout`      |
| Not `git worktree lock`ed                      | `locked`                |
| Holds a branch                                 | `detached-head`         |
| Non-pipeline worktree is not on main/default   | `protected-branch`      |
| Directory is `issue-NNN` or `<repo>-issue-NNN` | `not-pipeline-managed`  |
| Issue has no run in flight                     | `active-run`            |
| No **blocking** changes (see below)            | `uncommitted-changes`   |
| Branch has commits of its own                  | `no-commits-of-its-own` |
| Content already on the default branch          | `unmerged-content`      |

`no-commits-of-its-own` is a safety guard, not part of the merge test: a
worktree created at the tip of the default branch that has committed nothing yet
also has an empty content diff, and is indistinguishable from a run about to
start writing.

`active-run` is the one guard the sweep cannot derive from git: the in-flight set
is supplied by the caller, and each caller must answer "is my set authoritative
for the runs whose directories I am about to delete?"

| Caller                                              | In-flight source                                                                                                  |
| --------------------------------------------------- | ----------------------------------------------------------------------------------------------------------------- |
| Autonomous reconcile                                | `state.Running` — authoritative for the runs this process dispatched.                                             |
| `nightgauge worktree sweep`                         | `state.ActiveIssuesFromSnapshots`, per root — the machine-wide snapshot scan (see below).                         |
| `nightgauge doctor` (scan)                          | None, by design: substitutes `staleWorktreeAge` and never removes anything.                                       |
| `nightgauge doctor --fix` (`worktree.sweep` remedy) | `state.ActiveIssuesFromSnapshots`, per root, re-read at apply time; removes only the finding's own worktree.      |
| `nightgauge doctor --fix` (`layout.migrate` remedy) | `state.ActiveIssuesFromSnapshots` over the old and new pipeline-state directories; moves no worktree a run is on. |

**The CLI's in-flight set comes from the runtime snapshots** (#410). Before that
it passed nothing, so `active-run` was structurally unreachable from the command
line: one `nightgauge worktree sweep` during any run that was past its merge ran
`git worktree remove --force` on the directory that run was still executing in.
The set is now read per **canonicalized** root from
`runtime-<issue>-<runId>.json` in the clone's pipeline state directory
(`<git-common-dir>/nightgauge/pipeline`, shared by every checkout) — the layout
ADR-017 Decision 8 built to be readable "by a process with no registry" — and a
root whose snapshot directory cannot be read is **skipped entirely** rather than
swept blind.

An issue is treated as in flight when the **in-flight sidecar**
(`current-run.json` in each checkout's `nightgauge layout path checkout`) names it and the process it records is alive, or when its
snapshot is:

- **not terminal**, and either its recorded stage child is alive
  (`runstate.ProcessAlive`) or the file was touched inside
  `runstate.LivenessWindow` (30 min, the same constant the IPC orphan
  reconciler's ladder uses — one threshold, one authority). Note what that
  timestamp means: the snapshot is **refreshed at stage boundaries only** — the
  orchestrator persists at each stage's start and again when it completes, the
  IPC server on repo-carrying transitions, and no progress tick writes anything
  (there is no heartbeat). On the Go-scheduler path the persisted pid is never a
  live one either: the stage-start write clears it to 0 (#534) and the
  stage-completion write names a child that had already exited. That is why the
  sidecar arm exists — it is the one signal that path writes while the run is
  alive; or
- **paused** — a deliberate "resume later" that powers the restore prompt days
  later, so it is never aged out by the 30-minute liveness lease. It **is** aged
  out by `runstate.SnapshotRetention` (14 days, see below); or
- **terminal within the tail window** — the terminal marker lands before the
  worktree goes on both dispatch paths; or
- **unreadable / name-body mismatched** — counted as active and reported as a
  warning, and likewise bounded by `runstate.SnapshotRetention`. The one arm
  with no bound is a snapshot the scan could not `stat` at all: retention needs
  an mtime, and inventing "old enough" for the entry whose mtime failed to read
  would be the permissive guess in the one place a guess destroys directories.

**Retention does not require a resident server (#443).** The 14-day cap used to
live as a private constant inside the IPC orphan reconciler, which runs only
from a server's startup timer and `workspace.setRoot`. In a workspace where
`nightgauge serve` and the extension never run, nothing ever removed a paused or
corrupt snapshot — and the arms above then protected that issue's worktree
**forever**, turning the operator's own reclaim command into a permanent no-op
(the structural-no-op class, pointing the other way). The value now lives in
`runstate.SnapshotRetention` beside `LivenessWindow`, and both readers import
it: the reconciler collects past the cap, and this scan stops protecting past
it. Two copies of that number would be two answers to "is that run still
there?" waiting to disagree.

**The scan has a second consumer, and the bound reaches it too.**
`ActiveIssuesFromSnapshots` also feeds the autonomous compose reconcile
(`snapshotInFlightIssues` → `sweepOrphanedComposeProjects`), whose action is
`docker compose down -v` — named volumes nothing recovers. So the same fourteen
days now bound how long a paused run's **compose stack** is vouched for, not
only its worktree. Under `serve` that is not a behaviour change at all: the IPC
orphan reconciler runs in the same process and was already collecting the
snapshot past that cap, so the file the arm read was disappearing underneath it
anyway. Under `nightgauge autonomous run`, where no orphan reconciler exists,
the bound is the intended semantics — a pause nobody resumed in a fortnight is
not a pending decision. Either way the scan's warnings are logged before the
teardown, so an aged-out pause is named rather than silently swept.

**Every protection names its arm.** `ActiveIssues.Protected` carries, per
protected issue, the arm that vouched for it and the evidence that arm read —
`live-sidecar, pid 431`, `stage-child, pid 4312`, `timestamp-lease, 12m`,
`paused-snapshot, 13d`, `corrupt-snapshot, 1h`, `identity-mismatch, 2m`,
`unstattable-snapshot`. The first arm to grant a protection owns the reason; the
sidecar is read first because it is the only arm whose evidence is current. The
sweep carries that string onto `SkippedWorktree.ReasonDetail`, so the CLI prints
`skipped <path> (active-run: paused-snapshot, 13d)` and `--json` adds
`"reasonDetail"` beside `"reason"`. All eight arm strings are pinned: seven by
`TestActiveIssuesFromSnapshots_ProtectionReasonPerArm`, and
`unstattable-snapshot` by its own fixture, which needs a directory with read but
no search permission so that enumeration succeeds while every `lstat` inside it
fails. A renamed arm therefore breaks a test rather than the operator surface. Before
#443 every arm printed the identical `active-run` word and an operator auditing a refusal had to open the
state directory to tell a live process from a fortnight-old pause. The field is
empty for a caller with no arms to name — the autonomous reconcile protects from
its in-process registry — because a detail on a skip nobody attributed would be
a claim with no source.

Accepted residuals, stated rather than hidden: a live run with **no snapshot at
all** is not protected (that is a bug elsewhere; `--dry-run` remains for the
cautious operator), and protection is bounded by liveness rather than by mere
snapshot existence. It has to be — nothing latches terminal on the Go-scheduler
path and nothing removes the file after a crash, so an existence test would pin
every leaked worktree forever and make the operator's command a permanent no-op.
Warnings name every issue the scan declined to protect and why.

Reclaiming removes the worktree and deletes the local branch with `-D` (a squash
merge makes `-d` refuse it). Removal failures are logged at `[WARN]` rather than
swallowed — on both the inline and reconcile paths — so a leak is observable
when it happens instead of inferred days later from disk usage.

#### Pipeline Exhaust vs Blocking Changes (Issue #332)

The dirtiness test is **not** "does `git status` report anything". It is
`reclaim.ClassifyStatus`, and the line it draws is **tracked vs untracked**:

| Change                                                   | Class      | Reclaimable? |
| -------------------------------------------------------- | ---------- | ------------ |
| Untracked file under `.nightgauge/` or `.claude/`        | _exhaust_  | yes          |
| **Tracked** change under `.nightgauge/` or `.claude/`    | _blocking_ | no           |
| Anything outside those directories, tracked or untracked | _blocking_ | no           |

**Why this exists.** A workspace audit found nine leaked worktrees that `sweep`
refused permanently. `.worktrees/issue-1181` had zero tracked changes and
exactly one untracked file — the knowledge index (`README.md` at the time;
`index.md` since #1370), the scaffold
_the pipeline itself writes at issue pickup_. That made the tree read as dirty,
`sweep` skipped as `uncommitted-changes`, and because nothing ever removes that
file the skip was permanent. Since the worktree held the branch, `git branch -D`
refused too: cleanup blocked at both ends by the pipeline's own exhaust.

**Why "just exclude `.nightgauge`" is the wrong fix.** `.worktrees/issue-701`
held 209 **staged deletions** under `.nightgauge/pipeline/assessments/` (a
pre-ADR-024 in-tree path) — that
_is_ the deliverable of an open issue, with `origin/main` still tracking 45 of
those files. A sweep that excluded the directory wholesale would have destroyed
it and reported success. #237/#248 taught the dev gate that a bookkeeping-only
deliverable is real work; the tracked/untracked test is how the reclamation
tools learn the same thing, and it keeps #701 blocked while releasing the nine.

A `uncommitted-changes` skip now names the paths that produced it (`blocking` in
the JSON output), so the verdict is falsifiable from the sweep's own output
instead of requiring the operator to open the worktree.

The same classifier gates `nightgauge worktree recover`: a rescue commits
tracked bookkeeping changes (they are the deliverable) and never publishes
untracked exhaust (#202). The issue's knowledge files stay uncommitted for
`pr-create`, which scans them for secrets first (#4423).

#### A Pipeline Worktree on the Default Branch (Issue #332)

`.worktrees/issue-696` held `main`, which breaks the operator's own primary
clone outright:

```text
$ git checkout main
fatal: 'main' is already used by worktree at '.../.worktrees/issue-696'
```

Two changes:

- **Creation is refused.** `WorktreeManager.create` throws when the branch is
  the default branch. This also disarms its own stale-cleanup path, which runs
  an unconditional `git branch -D <branchName>`.
- **`sweep` can reclaim one that already exists.** The pipeline-managed test now
  runs _before_ the protected-branch test, so a clean `issue-NNN` worktree on
  the default branch is removed — **and its branch is kept**. A worktree whose
  directory name encodes no issue number is still `protected-branch`; the
  protection was aimed at a developer's deliberate `main` worktree, and a
  directory named `issue-NNN` is not that.

The merge test cannot decide this case: the default branch is the base, so it
has no commits of its own by construction and would land on
`no-commits-of-its-own` forever.

#### Compose Orphan Reconciliation (Issue #3050)

Per-issue docker compose stacks are named `issue-NNN`. A run killed before
`CleanupWorktree` leaves its containers, volumes, networks and images squatting
host ports, so a reconcile pass tears down the stacks whose run is gone.

**It runs on the autonomous reconcile cycle, and nowhere else** (#410). It used to
run from `NewScheduler` → `loadQueue`, which is the construction path of every
`nightgauge queue …` invocation and of the deps-gate / baseline-gate promote
commands — so `queue list`, a printf loop, ran `docker compose down -v
--remove-orphans` plus image removal as a side effect of being constructed. #403
moved the merged-worktree sweep off that path and left this one sitting beside it
with the same blind spot. **Construction removes no container, volume or
worktree.**

It runs **before** the merged-worktree sweep in the same cycle, and the order is
load-bearing (#410). The sweep protects with `state.Running` alone, so the only
worktrees it can reclaim belong to runs `state.Running` does not cover — exactly
the population whose compose protection is the active-worktree half of this
union. Sweeping first deletes that evidence and the teardown then runs `down -v`
on a live run's stack. The cost of this ordering is one graph-TTL cycle of latency
for a just-retired run's stack.

**The in-flight set is a union of three sources**, each covering what the others
cannot:

| Source                            | Covers                                                                                                       |
| --------------------------------- | ------------------------------------------------------------------------------------------------------------ |
| `as.state.Running`                | Runs this process dispatched — including one whose worktree was already reclaimed.                           |
| `execution.ActiveWorktreeIssues`  | Runs this process did **not** dispatch: cross-repo worktrees, a previous incarnation's runs.                 |
| `state.ActiveIssuesFromSnapshots` | A live run with neither: not dispatched here **and** its worktree already gone. Read per canonicalized root. |

Any source alone tears down a live run's named volumes, which nothing recovers.
An **undetermined** read of any of them vetoes the whole pass (see below). A
**paused** run's snapshot keeps its stack alive, which is what a pause means.

**Pacing** — the pass sits under the same graph-TTL gate as the other reconciles,
so a stopped, cooling-down, or fully saturated fleet reconciles nothing until a
slot frees; before #410 it ran on every Scheduler construction, so the pacing is
new exposure for compose. `nightgauge cleanup` is the operator path in the
meantime.

**The candidate set is bounded to the same roots** (#442). `docker compose ls
--all` is host-global — it lists every `issue-N` project on the machine with no
repo attribution — while all three protection sources are bounded by the scanned
repo roots. Before #442 a live run in a repo this workspace never registered (an
unregistered sibling, a repo dropped from the manifest) was protected by none of
them, and `down -v` destroyed its named volumes as an "orphan". The bound is the
project's own compose `ConfigFiles` (`docker compose ls --format json` emits the
list; `dockercompose.Project.ConfigFiles` carries it split):

| Project's compose files                                                             | Verdict                                                                    |
| ----------------------------------------------------------------------------------- | -------------------------------------------------------------------------- |
| Every file resolves inside a scanned root                                           | Candidate — torn down if no run is in flight                               |
| Any file resolves outside every scanned root                                        | Skipped, logged `skipped issue-N: compose files outside scanned roots (…)` |
| No `ConfigFiles` reported, or a path that cannot be resolved (relative, unreadable) | Skipped, logged `skipped issue-N: no resolvable compose files`             |

Containment is a path relation (`filepath.Rel` must not climb out), never a
string prefix — `/ws/repo` does not vouch for `/ws/repo-other` — and both sides
are cleaned and symlink-resolved first, so a file reached through a link that
leaves the root is outside. A file whose tail no longer exists is resolved
through its **deepest existing ancestor** with the missing suffix appended: the
population this pass exists to reap is a stack whose worktree the post-merge
cleanup already removed, and the compose file went with it. Refusing every
missing file would make the reconcile skip exactly its own orphans, and the
missing tail cannot widen what the resolution vouches for. **Every skip is
logged** under `compose-reconcile:`, because the skip line is the only evidence
that the pass was narrower than `compose ls` makes it look; a stack outside the
workspace is `nightgauge cleanup`'s to remove, from its own repo.

#### Active-Worktree Scanning — Single-Scanner Contract (Issue #323)

"Which issues have a live worktree?" is asked by three consumers — the autonomous
compose reconcile, `nightgauge doctor`, and `nightgauge cleanup` — and answered by
exactly one function, `execution.ActiveWorktreeIssues(roots)`.
Before #323 each consumer carried its own copy, and the copies had already
drifted into three different `issue-NNN` parsers and two different answers to
the question below.

**The answer is two values, not one: `(active, determined)`.** `determined=false`
means "I could not find out", which is not the same as "no worktrees exist". The
distinction is load-bearing because every consumer's next step is destructive or
advises one:

| Consumer                            | On `determined=false`                     |
| ----------------------------------- | ----------------------------------------- |
| Autonomous compose reconcile (#296) | Skip teardown, log a `WARN`               |
| `nightgauge doctor`                 | Report `compose_orphans` **unverifiable** |
| `nightgauge cleanup` (no `--all`)   | Refuse, naming the reason; exit non-zero  |

Conflating the two states means every compose project looks orphaned, and
`docker compose down -v` then destroys a live run's named volumes. `--all` is
exempt because it does not consult the set at all — it is the operator stating a
decision rather than the code inferring one.

**Roots are supplied by the caller, and must include every repo.** Since #229 a
cross-repo run registers its worktree in the TARGET repo, so scanning only the
launch root misses it (the #163/#229/#296 root cause). The scheduler passes
`repoScanRoots()` (launch root + injected resolver); CLI commands have no
resolver and pass `config.WorkspaceRepoRoots(cwd)`, which is the git toplevel
plus every `repositories[].path` in the workspace manifest. An empty root set is
`determined=false` — never an empty active set.

A root that no longer exists on disk is skipped; any other git failure
undetermines the whole answer, because a partial set is indistinguishable from a
complete one at the call site.

**One parser.** `execution.IssueNumberFromWorktreeDir` is the only function that
turns a worktree directory name into an issue number.
`TestExactlyOneWorktreeIssueParser` walks the AST of every non-test Go file and
fails if a second one appears — do not add an exemption; call the shared parser.

##### Worktree Directory Name Shapes

The two dispatch paths lay their worktrees out differently, and the scanner sees
both — often on the same machine, since a repo can be driven by the extension one
day and the Go scheduler the next:

| Creator                                             | Directory                                           |
| --------------------------------------------------- | --------------------------------------------------- |
| Go `execution.Manager` and VSCode `WorktreeManager` | `{worktree base}/{repo}-issue-{N}`                  |
| Go `execution.Manager`, before #2038                | `{repoRoot}/.nightgauge/worktrees/{repo}-issue-{N}` |
| VSCode `WorktreeManager`, before #2038              | `{repoRoot}/.worktrees/issue-{N}`                   |

Both dispatch paths now use one location and one name (ADR-024 § 9). The worktree
base is outside the working tree: `pipeline.worktree_base` from the machine or
local config tier, else `STATE/worktrees/<repo-key>`, resolved by
`config.ResolveWorktreeBase` and printed by `nightgauge worktree base`, which is
where the extension gets it. There is no in-tree default. `layout.WorktreePath`
refuses a path that, after symlink evaluation, is not directly inside that base. A
worktree created at a pre-#2038 location is found through `git worktree list` and
used where it is until its run ends; sweep and reclaim find worktrees at every
location the same way. Nothing moves them (the migration, #2040, moves idle ones).

**The `{repo}-` prefix is load-bearing, not decoration.** The base can be one
directory shared by several repositories (a configured `pipeline.worktree_base`),
so in a multi-repo workspace two repos' issue #42 would land on the same
directory without the prefix — one run checking out over another's tree.

Creation and teardown must never derive this name independently: `worktreePath`
is the single derivation, and both `ensureWorktree` and `CleanupWorktree` call it
(pinned end to end by
`TestWorktreePathDerivation_CreationAndTeardownAgree`, #400). A teardown that
computed its own path would silently leak the directory it failed to name.

`IssueNumberFromWorktreeDir` accepts **both** shapes by contract — that is the
single-parser rule above, not a leniency: it takes the last `issue-` in the base
name and reads the digits after it, so `issue-42` and `nightgauge-issue-42` both
resolve to 42.

#### Stranded Merged Branches (Issue #912)

The sweep above deletes a merged branch only as a **side-effect of reclaiming
the worktree that held it**: it drives entirely off
`git worktree list --porcelain`, so a merged branch whose worktree is _already
gone_ is out of its reach permanently. Nothing else enumerated branches, and
`doctor` had arms for worktrees and stashes and none for branches.

On 2026-08-25 three squash-merged branches sat in the core repo, each confirmed
SAFE-DELETE by `scripts/branch-merged-check.sh`, while `worktree sweep
--dry-run` reported "no reclaimable worktrees" and `doctor` reported
`healthy`. A workspace-wide scan then found **12 across four repos**. The
asymmetry that produces them is the tell: the same session merged three PRs
identically, and the one worktree left in place was reclaimed completely —
worktree _and_ branch — while the two whose worktrees a human removed first
stranded their branches. **Removing a worktree by hand strands its branch**,
because the reclaimer keys off the worktree.

`execution.ScanStrandedBranches` enumerates local branches, drops those a
worktree still holds and the default branch, and classifies the rest with
`mergedIntoBase` — the same **content diff** the worktree pass uses, never
ancestry, which is a false negative for every squash merge. Surfaced in two
places:

- `nightgauge worktree sweep` prints a `stranded` block after the worktree
  verdicts (`WorktreeSweepOptions.ReportStrandedBranches`, opt-in so the
  daemon's periodic sweep does not compute a report nobody reads).
- `doctor`'s `stranded_branches` arm, so the condition is visible without
  running a sweep.

**Report-only, permanently — this is a design decision, not an unfinished
one.** Whether a branch is "pipeline-managed" is decided by the worktree
_directory_ name (`issue-NNN`, see `IssueNumberFromWorktreeDir`) and never by
the branch name, so at exactly the moment this scan applies the worktree is
gone and the provenance signal with it. A deleting version could not tell a
pipeline branch from a developer's, and merged-ness does not rescue it: a
developer may keep a merged branch on purpose. Giving branches a real
provenance marker is a separate design change. Until then the product names
the condition and the human runs the delete.

##### The merged-PR second door (#916)

The content test is right for squash merges and wrong in one direction: once
the default branch evolves a file the branch owns, the diff is non-empty again
and a merged branch reads as unmerged **forever**. That is fail-closed and
therefore safe, and it made a real branch vanish from this report within an
hour of the scan shipping — a later PR touched `CLAUDE.md`, which the branch
also owned. Under-reporting is the safe direction, but a report that goes quiet
as the tree moves is the invisibility #912 was filed to end.

`WorktreeSweepOptions.MergedPRLookup` was written for exactly this in #593 —
and **no production call site set it between #593 and #916**. The mechanism had
a doc comment and two unit tests, each supplying the callback itself, so every
test passed while the door was closed everywhere it mattered. Unpinned Wiring,
pinned now by a source-level test
(`TestEveryProductionSweepCallSiteOpensTheMergedPRDoor`) that fails when any
non-test `WorktreeSweepOptions`/`StrandedBranchOptions` literal omits the field.

`github.NewMergedPRLookup` is the production door, supplied by all three sweep
call sites (CLI, `doctor`, the autonomous scheduler). Two properties are
load-bearing:

- **Lazy.** The merged-PR index query is issued on first use and never before,
  and callers consult the door only after the content test has already reported
  a branch unmerged. A workspace whose branches all pass the content test
  spends **zero** forge quota — which matters because the daemon runs this
  every reconcile cycle across every root, and #842 is an open epic about that
  budget. Measured on this repo with five stranded branches: **2 requests,
  1 GraphQL point** for the whole sweep.
- **Fail-open toward keeping.** Any failure — no auth, no network, no PR, no
  containment — leaves the content test's verdict standing. The door can only
  move a branch from "kept" to "reported", never the reverse, so a broken door
  costs visibility and never work.

The index is **one page of 100**, GitHub's per-connection maximum. This is not
a taste choice: `first: 250` is rejected outright, the door swallows the error
by design, and the symptom is every lookup answering not-found — the whole
feature silently doing nothing, indistinguishable from a repo with no merged
PRs. It shipped that way for one run and only a live probe found it, because no
fake-backed test has GitHub's page limit. The bound and the clamp both have
tests now, and an index failure logs at WARN rather than passing in silence.

Every keep is pinned by a test, because the cost of a false positive here is a
human deleting real work on the report's say-so: unmerged content, unpushed
work, a branch with no commits of its own, one a live worktree holds, and the
default branch are each kept for a named reason, and an unreadable root reports
**unverifiable** rather than clean.

### Serialised Worktree Mutation (Issue #1163)

`git worktree add` creates `$GIT_COMMON_DIR/worktrees/<id>/` with `mkdir()` and
then, as its very next action, writes a `locked` file into it — git's own source
comment says the file exists "to prevent it from being pruned while being
created". Between those two syscalls the entry has neither `locked` nor
`gitdir`, which is exactly the state git's `should_prune_worktree()` classifies
as prunable. A prune landing inside that window deletes the half-built directory
and the add dies with:

```text
fatal: could not open '.git/worktrees/<id>/locked' for writing: No such file or directory
```

Nightgauge does both operations against the same repo root concurrently by
design: runs dispatch up to `max_concurrent` while the scheduler's sweep ticker
reclaims merged worktrees. The failure surfaces as an unexplained pipeline start
failure that names nothing about the sweep, so it triages as a mystery. Issue
#1160 fixed the test fixture that exposed the same window in CI (by routing
fixtures through `internal/gittest`); that does nothing for production, where
the prune is deliberate and the concurrency is the point.

**Every worktree mutation therefore goes through `internal/gitworktree`.** It is
a chokepoint, not a helper: the mutating `exec.Command("git", "worktree", …)`
calls no longer exist at their call sites, so a new caller cannot bypass the
lock by writing its own. `Do(repoRoot, func(*Session) error)` is the compound
form — a teardown's `remove` → `os.RemoveAll` → `prune` is one critical section,
not three, because a creation slipping between the removal and the prune is the
same defect. `Add` / `Remove` / `Prune` are the single-operation wrappers.

What is _not_ serialised: `git worktree list`. It is read-only, it backs whole
sweeps that would otherwise hold the lock for their duration, and every consumer
already handles an entry vanishing between the listing and the act.

**Two locks, deliberately.** The in-process mutex is keyed on the repository's
git **common directory**, so a teardown naming a linked worktree and a creation
naming the repo root contend on one lock instead of two. That covers the daemon.
It does not cover a second process, and nightgauge has several — `nightgauge
worktree sweep` and `nightgauge cleanup` are separate processes, the VSCode
extension's `WorktreeManager` is a third, and the operator's shell is a fourth —
so the mutex is layered over an advisory `flock` on
`$GIT_COMMON_DIR/nightgauge-worktree.lock`. A crashed holder releases it via the
kernel; a wedged holder is waited on for `flockTimeout` (30s) and then bypassed
with a WARN, because a hardening measure must not become an outage.

Neither lock constrains git itself. `git gc` runs `git worktree prune --expire`,
and a hand-run `git worktree prune` takes no lock of ours. The guard shrinks
third-party exposure rather than eliminating it, which is the most a
cooperative advisory scheme can do.

### The Scheduler Lease — One Scheduler Per Workspace (Issue #1349)

Two autonomous schedulers could run against one workspace, and nothing checked.
`nightgauge serve` attaches one in-process; `nightgauge autonomous run`
constructed a second, independent one. The `activeRuntimes` map and the
`PerRepoMax` ceiling are **per process**, so neither could see the other: both
read the same board, both dispatched the same issues, and each was correctly
inside its own concurrency budget the whole time.

The PID sidecar (#388) already recorded which process served which workspace,
but it was never consulted as a lease. Its collision rule is deliberately
last-writer-wins, because its job is orphan attribution for `doctor` and
refusing to write a bookkeeping file would be a worse trade than an inaccurate
one. A lease is the opposite contract — its whole purpose is to refuse — so it
is a separate mechanism rather than a change of heart in that one.

**A separate lock file, not the sidecar.** The sidecar is written through
write-temp → fsync → rename, which replaces the inode on every heartbeat. An
advisory lock lives on an _inode_, so a flock on the sidecar would be released
by its own holder's next heartbeat: a lock that reports success and protects
nothing, which is worse than no lock. The lease flocks `serve.lock` in the
checkout's own git directory (`.git/nightgauge-worktree/serve.lock` for the
main checkout, `nightgauge layout path checkout serve.lock` in general), created
once and never renamed: one daemon per checkout
([ADR-024 § 7](decisions/024-data-and-state-layout.md#7-per-clone-and-per-checkout-data)).
The lock is on a file, so a path spelled with different case cannot defeat it.
A workspace outside git, which has no checkout directory, flocks
`<STATE>/serve/<key>.lock` beside the `.json` the sidecar keeps. That `<key>`
encodes the workspace root reversibly — see
[The serve registry](#the-serve-registry-issue-1426), which is where a lock
file left behind by a killed daemon gets reclaimed.

**flock is the authority; the sidecar is only the report.** The kernel releases
an advisory lock when the holder dies, however it dies — SIGKILL, panic, power
loss. That makes "is it held?" a direct observation of liveness, with none of
the races a PID check has: a PID can be recycled between the read and the
decision, and a heartbeat can be stale on a healthy daemon whose laptop was
asleep. The PID and heartbeat answer _who_ holds it, never _whether_. An
unreadable sidecar therefore downgrades the message ("another process") and
never the verdict.

The implementation moved out of `internal/gitworktree` into
[`internal/flock`](#serialised-worktree-mutation-issue-1163) so there is one
advisory lock in the tree. A second copy would be fixed in one place and not the
other, and a locking bug stays invisible until the day two processes do the
thing the lock existed to prevent.

**Clearing the global quota cooldown (#2551).** After a quota failure the
scheduler suspends dispatch until `QuotaCooldownUntil`, except in repositories a
[stored key covers](CONFIGURATION.md#scope-spend-cap-and-expiry-for-a-stored-provider-key) during a plan pause. Run
`nightgauge autonomous clear-cooldown` to lift it. Like `clear-failures`, it
clears the cooldown on the running daemon's scheduler (`autonomous.clearQuotaCooldown`)
and falls back to the state file when no daemon is up. It reports the
deadline it removed. `--json` prints `{daemon, cleared, previousUntil}`, plus
`found` on the offline path.

**What each entry point does with a held lease:**

|                                |                                                                                                                                                                                    |
| ------------------------------ | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `nightgauge autonomous run`    | Refuses, naming the holder's PID and workspace. `--attach` makes it exit 0 instead — the running scheduler keeps the work                                                          |
| `nightgauge serve`             | **Starts anyway**, serving IPC without attaching a scheduler, and logs why                                                                                                         |
| `nightgauge autonomous status` | Prints the lease line whether held or free                                                                                                                                         |
| `nightgauge doctor`            | `serve_lease` — clean when free or healthy, a finding only when wedged; `ledger_daemon_coverage` — a finding when a live, working daemon writes no API-ledger records here (#1913) |

`serve` does not refuse, and that asymmetry is deliberate. It is also the stdio
IPC server the extension talks to, one per extension host, so **two VS Code
windows on one workspace folder legitimately run two of them**. Failing the
second would take that window's entire Nightgauge integration down in order to
prevent a duplicate scheduler — trading a real outage for a hypothetical one.
The lease gates the scheduler attachment, not the command.

**A wedged holder is stale, not stealable.** A heartbeat older than
`ServeLeaseStaleAfter` (two intervals — one missed tick is a slow disk, two is a
daemon that stopped doing the one thing it does unconditionally) marks the lease
stale. That is a _description_: the holder still holds the lock, and stealing a
lock from a live process produces exactly the two-scheduler state this prevents.
So staleness is what the refusal message and `doctor` report, never what makes a
takeover legal. The repair is to stop that process; the lease frees itself the
moment it exits.

`doctor`'s `serve_lease` arm is distinct from `orphaned_processes` (#341) even
though both read the same claim directory. That arm asks a machine-wide question
and expires a claim after 24 hours, because its cost of being wrong is naming a
healthy daemon an orphan. This one asks a workspace-scoped question on a
two-heartbeat clock, because its cost of being wrong is an operator waiting on a
daemon that is never coming back.

#### The socket is a separate endpoint from the lease (#1429)

The lease decides who _schedules_. It does not decide who owns
the daemon socket, and until #1429 nothing did: `BindSocket` unlinked
the path unconditionally before listening, so a second `serve` took it from a
live first one. `unlink()` detaches the name from the listening socket's inode
— the first daemon kept accepting on an inode nothing could name, and every
subsequent dial reached the second. No error, no log.

`BindSocket` now probes before it clears: it dials the path, and unlinks only
when nothing answers. A path that accepts belongs to someone and is refused
with `ErrSocketInUse`; a refused or absent path is a crashed daemon's leftover
and is cleared as before.

`serve` treats that refusal as routine and keeps running. It is two transports:
a private stdio pipe per extension host — legitimately one per VS Code window —
and this one workspace-wide socket. The second window's daemon serves its own
extension over stdio while terminal CLI calls keep reaching the daemon that
bound the socket first.

Two caveats, both deliberate:

- **It is not mutual exclusion.** Two daemons starting inside the probe window
  can still both bind. That race belongs to the lease, not to `BindSocket`.
- **The socket owner is not necessarily the lease holder.** Whichever daemon
  binds first keeps the socket, and it may be the one without the lease —
  which matters because a lease-less daemon still has a wired pipeline
  scheduler today (#1430).

### The Serve Registry (Issue #1426)

`<STATE>` is the machine-state root (`internal/layout.StateHome`, ADR-024 § 8):
`NIGHTGAUGE_STATE_HOME`, then `$XDG_STATE_HOME/nightgauge`, then
`~/.local/state/nightgauge` on Linux, `~/.nightgauge/state` on macOS and
`%LOCALAPPDATA%\nightgauge\state` on Windows. Before #2031 the registry lived in
`~/.nightgauge/serve/`; claims are daemon-lifetime records, so they are not
moved, and a daemon started by the new binary writes its claim in the new place.
While that legacy directory exists, a lease also takes the workspace's lock in
it: a daemon from the previous release holding it refuses the new one (and is
named in the refusal), and a new holder keeps it so a previous-release daemon
started later refuses in turn. #2040's migrator retires the legacy directory.

`<STATE>/serve/` is the only machine-local record of which workspace roots
have run a daemon. It holds two files per workspace — the `.json` claim record
(#388) and the `.lock` file the lease flocks (#1349) — and until #1426 it could
not be used as a registry, because almost none of it was live. Measured on a
maintainer machine: **150 records, 143 naming a workspace root that no longer
existed; 191 lock files, 174 with no record at all.**

A registry that is 95% dead is worse than no registry: it invites a feature to
be built on it and then to be over-broad in a way that only shows up on a
machine with history. [ADR-019](decisions/019-relayed-resolve-routing.md)
rejected an approach for exactly that reason. Three separate mechanisms
produced the state, and all three are closed.

**Nothing ever removed anything.** `RemoveServeSidecar` runs only on a clean
shutdown, and only while the record still names the exiting pid, so anything
killed, crashed or reparented left its record behind permanently — and lock
files were never unlinked by any path at all. `runstate.PruneServeRegistry` is
the sweep that was missing. It runs on **daemon start** (`StartServeSidecar`)
and at the top of `nightgauge autonomous run`, after that command has taken its
lease; a machine that uses the directory at all therefore cleans it. It is
best-effort by construction — no error, and a file it cannot remove is left for
the next sweep — and it logs a line only when it actually removed something.

What counts as dead is deliberately narrow, because every rule can fail toward
deleting the evidence `doctor` reports on:

| Record                                             | Verdict                                                                                                                                           |
| -------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------- |
| Live pid, fresh heartbeat                          | **Kept** — healthy                                                                                                                                |
| Live pid, cold heartbeat                           | **Kept** — this is doctor's `serve-lease-wedged` finding, and the report needs the record to name the holder                                      |
| `workspace_root` no longer on disk                 | **Removed** — 143 of the 150 measured; no daemon serves a directory that is not there                                                             |
| Dead pid **and** cold heartbeat                    | **Removed** — both, not either: a pid that died a minute ago still has a fresh heartbeat and doctor may still be attributing a recycled pid to it |
| Read, and unparsable                               | **Removed** — writes are atomic, so this is not a torn write; it is a file no reader can use                                                      |
| Could not be **read** at all                       | **Kept** — see below; the opposite verdict from the row above, and deliberately so                                                                |
| `stat` fails for any reason other than "not found" | **Kept** — a permission error or an unreachable network mount must not read as a deleted workspace                                                |

The last two rows are one rule seen from both sides, and the pair is the point.
`os.ReadFile` failing says **nothing whatever** about the daemon a record
describes — an `EACCES`, an `EIO` or an `EMFILE` is a fact about this sweep, not
about that process — so it cannot be collapsed into the same nil byte slice an
empty file produces. Doing so deletes a live daemon's claim, and the blast
radius is not one file: descriptor exhaustion mid-sweep makes every record in
the directory unreadable at once, so a single pass would erase the claims of
every live daemon on the machine and, with them, the lock files those claims
explain. `runstate.ServeRegistryFile.ReadErr` is what keeps the two apart.

**A lock file is removed only when this process can take it**, and only when no
surviving record explains it. The flock is the authority on whether a lease is
held — the kernel releases it however the holder dies — so "I got the lock" is
the only proof that a lock file is litter. On a platform with no advisory lock
nothing can be proved and no lock file is touched.

**The sweep and lease acquisition are mutually exclusive.** Unlinking a lock
file is the first thing in the tree that ever made a lease lock's path stop
naming the inode an acquirer had already opened, and `acquireServeLease` opens
the path and flocks the descriptor as two statements. Interleave an unlink
between them and one workspace has two lease holders — the state
[#1349](#the-scheduler-lease--one-scheduler-per-workspace-issue-1349) exists to
prevent:

```text
acquirer: open(path) -> fd on inode I            (not locked yet)
sweep:    flock(I) ok -> unlink(path) -> unlock   (no record explained I)
acquirer: flock(fd) ok                           -- on an UNLINKED inode
next:     open(path) O_CREATE -> inode J -> flock(J) ok
```

The window is not exotic: the sweep targets a lock precisely when no record
explains it, which is the state of every daemon between taking its lease and
writing its first sidecar. Resolved the other way — the sweep still holding the
flock when the acquirer tries — the acquirer's deliberate zero timeout turns a
momentary sweep into a **permanent** refusal, which for `serve` means a process
that runs its whole life with no scheduler attached and for `autonomous run` a
hard exit.

Neither is a timing problem to be widened away. Both are the absence of mutual
exclusion between a compound read-modify-write ("open then flock") and a
compound mutation ("flock then unlink"), so one guard —
`<STATE>/serve/nightgauge-registry.guard`, held across each of them and
across neither anything else — removes both. Same shape as the
[worktree mutation guard](#serialised-worktree-mutation-issue-1163). Nobody
holding it ever blocks on a second lock (both flock the lease file with a zero
timeout), so there is no lock ordering to get wrong; the guard's name ends in
neither `.json` nor `.lock`, so the walkers skip it structurally and no sweep
can reclaim the file it is holding; and where the platform has no advisory lock
the guard is skipped, because nothing can unlink a lock file there either. A
sweep that cannot take the guard removes **nothing**, and a lease acquisition
that cannot take it **fails** rather than failing open.

**The name was one-way.** A file was named by the first 16 hex digits of
`sha256(root)`. That is adequate for a record, which carries `workspace_root`
inside it, and fatal for a `.lock`, which carries nothing: an orphaned lock
named a workspace **nothing on the machine could recover**. The key is now a
reversible encoding of the normalized root — `[A-Za-z0-9._-]` kept as itself,
the path separator written `~`, every other byte `%XX` — so
`~srv~acme~repo.json` says what it is and `ls` is legible:

```text
before:  d69863189a333ba5.lock          # names nothing recoverable
after:   ~srv~acme~repo.lock            # runstate.ServeRegistryWorkspaceRoot decodes it
```

Base64 was rejected: it expands by a third against a `NAME_MAX` ceiling and
gives back an unreadable listing, which was half of what the hash cost. Only
uppercase hex is accepted in an escape, so one workspace can never have two
names. A root too long to fit one path segment (the ceiling budget also covers
the atomic writer's `.<random>.tmp` suffix) falls back to a bounded hash key,
which `ServeRegistryWorkspaceRoot` reports as **undecodable rather than
guessed** — the record still names its root, and the prune reclaims an orphaned
lock without having to name it.

**Two walkers would disagree.** `doctor`'s `eachServeClaim` walked the
directory with its own `ReadDir` and its own suffix filter, and the prune would
have been a second. `runstate.EachServeRegistryFile` is now the one
enumeration: it owns the directory, the `.json`/`.lock` filter, the exclusion of
in-flight `.tmp` files, and the key decode. `doctor` keeps its own record
_shape_ — it is a reader of a schema it does not own — but no longer its own
directory walk, and a source-level test pins that.

**Tests no longer write into the operator's `HOME`.** The bulk of the 143 dead
records were test suites resolving the machine-global directory against the real
home: `t.TempDir()` roots under `/var/folders/...` and worktrees since
reclaimed. That was handled one test at a time with `t.Setenv("HOME", ...)`,
which is the wrong shape for it — forgetting is silent and only accumulates. The
isolation is now the test **binary**'s, via `internal/hometest.Isolate` called
from `TestMain` in every package that reaches the registry (`internal/runstate`,
`internal/doctor`, `cmd/nightgauge`), and each of those packages pins it with a
test that isolates nothing itself and asserts it still cannot reach the real
home. Before the change a full run of those three suites left four
unattributable `.lock` files in the ambient `HOME`; it now leaves none.

### Stash Reclamation (Issue #330)

Same two-half shape as worktree reclamation, for the same reason. A stage that
needs a clean tree to measure against (the CI-gate baseline detector, the
"preserve unrelated work" paths) stashes first and pops after; a stage killed
mid-run never reaches the pop.

```bash
# Restore the pipeline stashes this repo is still carrying (default action)
nightgauge stash sweep [--workdir <repo>] [--issue N] [--dry-run] [--json]

# Discard them instead — explicit opt-in, destroys whatever was stashed
nightgauge stash sweep --drop
```

**Every pipeline stash carries one name, and only that name is reclaimable:**

```text
nightgauge:<purpose>:<issue>:<stage>
e.g. nightgauge:baseline:289:feature-validate
```

`reclaim.StashName` builds it; `reclaim.ParseStashMessage` reads it, searching
for the `nightgauge:` marker rather than anchoring at the start (git renders
every stash as `On <branch>: <message>`).

**A stash without the marker is UNOWNED and is never touched** — reported as
`unowned`, never acted on. This is the `determined=false` contract from #323
applied to stashes: an operator's own `git stash -m "wip before the refactor"`
is indistinguishable from a pre-marker pipeline stash, and no heuristic over
free-form messages is safe enough to delete on.

| Skip reason      | Meaning                                                           |
| ---------------- | ----------------------------------------------------------------- |
| `unowned`        | No marker — ownership unprovable, so never reclaimed              |
| `other-issue`    | Owned, but belongs to a different issue than `--issue`            |
| `other-branch`   | Recorded on another branch, or `HEAD` is detached (restore only)  |
| `dirty-tree`     | Restoring would collide with uncommitted work                     |
| `restore-failed` | `git stash pop` refused; the stash stays, the tree is rolled back |

`dirty-tree` uses the same exhaust classifier as the worktree sweep — a
scaffolded knowledge README does not count as a collision.

**A restore only pops a stash recorded on the checked-out branch** (#1938).
The stash stack is shared by every worktree, so a clean tree is no protection:
a `feat/…` baseline popped onto `main` conflicts on files nobody touched. Run
the sweep from the worktree of the branch the stash names. `--drop` does not
touch the tree and ignores branches.

**A pop that fails leaves the tree as the sweep found it.** A conflicting pop
writes markers, an unmerged index and the stash's untracked files before git
gives up. The sweep resets tracked files to `HEAD` (the dirty-tree check has
already proved there were no tracked changes), removes only the stash's own
untracked files that were not there before, and compares `git status` with
the status it read before the pop. If they differ, the error says the tree
was NOT restored.

**Refs renumber on every removal** (dropping `stash@{1}` makes `stash@{2}`
become `stash@{1}`), so the sweep re-resolves each stash by message immediately
before acting. Iterating a captured list would act on the wrong stash from the
second removal onward — and with a mix of owned and unowned entries, the wrong
stash is the operator's.

**Inline half:** `ResetPipeline` **drops** every pipeline stash in the repo
before its hard reset (#289 AC5). Drop rather than pop, and the distinction only
matters here: the reset wipes the tree milliseconds later, so anything popped is
discarded anyway, while a pop-based reclaim can only ever clear one stash —
restoring the first dirties the tree and makes the second unpoppable.

**When neither half runs:** a SIGKILL executes no cleanup at all, so the reclaim
cannot be made reliable. What is guaranteed is that a leak is not _silent_ — the
stage-exit record carries `unreclaimed_stashes` (see
[STAGE_EXIT_DIAGNOSTIC.md](STAGE_EXIT_DIAGNOSTIC.md)), and `nightgauge doctor`
reports them per repo with age.

### Pipeline Reset Secret Scan (Issue #4434)

`nightgauge git reset-pipeline` (IPC method `git.resetPipeline`) commits
unlanded work before its hard reset. It first runs gitleaks over the staged
changes, with the same arguments as the pre-push gate:

| Scan result            | What the reset does                                       |
| ---------------------- | --------------------------------------------------------- |
| No finding             | Commits the work, then resets                             |
| A finding              | Refuses; makes no commit, and the work stays staged       |
| The scan cannot run    | Refuses in the same way                                   |
| gitleaks not installed | Commits the work, logs that it was not scanned and resets |

After a refusal, remove the secret, or add a false positive to
`.gitleaksignore` as `<file>:<rule>:<line>`, and reset again.

### Preserved-WIP Reclamation (Issue #1105)

The third leak in the same family, and the only one that had a writer and no
reader at all. When a guard terminates a stage with uncommitted work,
`preserveWorkInProgress` (#128) commits the worktree in place and anchors that
commit under `refs/nightgauge/wip/`, outside `refs/heads/`, so the re-dispatch
teardown (`worktree remove --force` + `branch -D` + fresh `worktree add`) cannot
orphan it.

That namespace had exactly one writer and zero readers. Nothing listed it, no
`doctor` arm reported it, nothing pruned it, and — the failure that produced
#1105 — nothing consulted it when the same issue was dispatched again. A run
killed on 2026-08-28 preserved 13 paths; the branch and worktree were then
cleaned up, leaving the commit reachable only through the ref; the next day the
issue was re-dispatched and planned from scratch without mentioning it.

```bash
# What is preserved here: issue, stage branch, commit, path count, age
nightgauge wip list [--workdir <repo>] [--issue N] [--json]

# Remove anchors whose content is already in the base ref
nightgauge wip prune [--dry-run] [--base-ref <ref>] [--json]

# Abandon one issue's preserved work explicitly
nightgauge wip prune --issue N --discard
nightgauge wip prune --ref refs/nightgauge/wip/<name> --discard
```

**Pruning is deliberately narrow.** A ref pins its whole object graph against
`git gc`, so the namespace grows without bound — but it is also the last copy
of work the pipeline itself destroyed. So the automatic door opens on exactly
one proof: every path the preserved commit touches already reads identically in
the base ref. Everything else is KEPT and reported.

**Merged-ness is CONTENT, never ancestry**, for the reason
`ScanStrandedBranches` gives: squash merge is this workspace's only merge shape,
and an ancestry test would report that nothing has ever landed while looking
correct doing it. The diff is restricted to the commit's own paths, so the
verdict does not decay as the base branch moves.

**There is no age-based expiry, and there will not be one.** Preserved work does
not become less valuable by being old; "it was three weeks ago" is not evidence
that it landed. The second door is an operator naming the work with `--discard`
plus an explicit `--issue` or `--ref` — a bare `--discard` is refused, because
it would delete every preserved commit in the repository.

| Verdict      | Meaning                                                        |
| ------------ | -------------------------------------------------------------- |
| `landed`     | Content already in the base ref — pruned automatically         |
| `discarded`  | Operator named this ref/issue with `--discard`                 |
| `not-landed` | Carries content the base lacks — kept, this is unsalvaged work |
| `unknown`    | Classification failed — kept, never "safe to delete" (#296)    |

Deletion is compare-and-delete against the SHA the scan observed, so a
concurrent kill that re-anchors the ref at newer work is not clobbered.

**Two other readers close the loop.** `nightgauge doctor` reports outstanding
anchors as the `preserved_wip` arm, alongside the worktree, stranded-branch and
stash arms — warning-only, no age threshold, since a WIP ref only ever exists
because a stage was killed. And the dispatch path itself
(`ConcurrentPipelineManager`) logs the issue's preserved anchors, with the
recovery command, **before** the worktree teardown that makes the ref the only
remaining path to the work.

### Handoff and Work-Order Operations

Two read-only verbs for a workspace that spans several repositories. Both are
deterministic Go: no LLM call, and the same inputs give the same output.

#### `nightgauge handoff` — roll up session handoff headers (Issue #1481)

A session handoff is a markdown file a session rewrites at its end. Its header
is a YAML mapping inside an HTML comment:

```markdown
<!-- nightgauge:handoff
repo: acme-api
session: 12
updated: 2026-09-30
tip: 3542de0d
open_issues: 41
open_prs: 2
next: [acme-api#88, acme-api#91]
needs:
  - { from: acme-web, issue: acme-web#17, what: the login redirect }
provides: []
-->
```

```bash
# A directory contributes its *.md files; ones without a header are skipped
nightgauge handoff <dir-or-file>... [--workspace-root <dir>] \
  [--checkout repo=path ...] [--ref origin/main] [--max-age-days 7] [--json]
```

The header's `tip` is measured in a local checkout of its `repo`, found by
`--checkout repo=path` or as `<workspace-root>/<repo>` (default: the parent of
the current checkout). Nothing is fetched, so fetch first for the forge's
answer. A repo with no checkout is reported as `handoff-tip-unmeasured` (info),
never as fresh. A scalar is read exactly as written, so a tip such as
`0123abcd` or `12791854` is never reinterpreted as a YAML number.

| Code                             | Severity | Meaning                                                     |
| -------------------------------- | -------- | ----------------------------------------------------------- |
| `handoff-stale`                  | finding  | `tip` is behind `--ref`, or `updated` is past the age limit |
| `handoff-tip-unresolvable`       | finding  | `tip` is not a commit in the repo's checkout                |
| `handoff-header-missing`         | finding  | A file argument has no header block                         |
| `handoff-header-unparseable`     | finding  | The block is not a YAML mapping, or `updated` is not a date |
| `cross-repo-need-unmaterialized` | finding  | A `needs` or `provides` row has no `issue`                  |
| `cross-repo-row-malformed`       | finding  | A `needs` or `provides` row is not a mapping                |
| `handoff-tip-unmeasured`         | info     | No checkout, or `--ref` does not resolve; staleness unknown |

Exit codes: `0` no findings, `1` findings, `2` could not run. An info-only
report exits `0`.

`--json` shape:

```json
{
  "ref": "origin/main",
  "max_age_days": 7,
  "as_of": "2026-10-01",
  "handoffs": [
    {
      "path": "handoffs/acme-api.md",
      "header": {
        "repo": "acme-api",
        "session": "12",
        "updated": "2026-09-30",
        "tip": "3542de0d",
        "open_issues": 41,
        "open_prs": 2,
        "next": ["acme-api#88"],
        "needs": [{ "from": "acme-web", "issue": "acme-web#17", "what": "…" }],
        "provides": [],
        "raw": { "…": "every key in the block, as YAML decoded it" }
      },
      "checkout": "/src/acme-api",
      "ref": "origin/main",
      "tip_behind": 0,
      "days_since_updated": 1,
      "findings": []
    }
  ],
  "skipped": ["handoffs/README.md"],
  "findings": [
    {
      "code": "handoff-stale",
      "severity": "finding",
      "path": "…",
      "repo": "acme-api",
      "message": "…"
    }
  ]
}
```

`header` is `null` when the file has no parseable block. `tip_behind` and
`days_since_updated` are `null` when not measured. Arrays are always present,
never `null`.

#### `nightgauge next` — rank Ready, unblocked work by a programs file (Issue #1481)

```bash
nightgauge next --programs <file> [--owner <org>] [--project N] [--repos a,b] [--json]
```

The programs file is ordered work. Each program selects its issues by a label:

```yaml
label_prefix: "program:" # optional; a program's selector is <prefix><id>
ready_status: Ready # optional; the board Status that means ready
exclude_labels: [blocked] # optional; an issue carrying one is blocked
programs:
  - id: billing
    rank: 1 # optional; unranked programs follow, in file order
    title: Customers can pay
    repos: [acme-api, acme-web] # optional; default every repo read
  - id: onboarding
    rank: 2
    label: area:onboarding # optional; overrides <prefix><id>
```

Unknown keys are ignored, so a richer registry can serve as the programs file
unchanged. The repos read are `--repos`, else every repo the file names, else
the sibling checkouts with `.nightgauge/config.yaml`. Each repo's board is
resolved as the scheduler resolves it.

Readiness comes from the board Status. "Unblocked" comes from the cross-repo
dependency graph `nightgauge graph build` prints, judged by the autonomous
scheduler's rule so the frontier `next` reports is the one dispatch acts on
(#2573). A dependency — GitHub's `blockedBy` relation or one declared in the
issue body — on an issue on a board that was read blocks while that issue is
open. A dependency on an issue on no board read, usually in another
repository, is looked up on GitHub in one batch per repository: CLOSED
satisfies it, OPEN blocks it (listed in `blocked_by`), and a state that cannot
be confirmed blocks it too and is listed under `unresolved_dependencies`. An
issue is also blocked when it is in a dependency cycle, carries an exclude
label, or has a truncated label set, because then an exclusion cannot be ruled
out.

**A closed program blocker needs the post-merge validation marker (#2574).**
Closure says the PR merged, not that the base branch was green afterwards. A
closed blocker that is a program member (it carries a `program:` label) satisfies
the edge only when a trusted comment on it — by a user with write access or a
trusted bot — carries:

```text
<!-- nightgauge:validated sha=<merge-sha> -->
```

This is the only marker the post-merge hook writes.

`nightgauge hook post-merge` (and the scheduler's in-process post-merge path)
posts that comment only when the merge commit verifies `green`, the verdict
`nightgauge ci checks-complete` exits `0` for, and posts nothing when one is
already there. Its result reports `validationMarker`: `written`, `present`,
`not_green`, `not_wired` or `error` (which sets `failed`). Without the marker
the dependent is listed under `unvalidated_dependencies`; when the blocker's
labels or comments cannot be read it fails closed under
`unresolved_dependencies`. The autonomous scheduler applies the same rule
(rejection reason `blocked-by-unvalidated-dep`), and a program blocker that is
open "In review" does not release its dependents there either. A closed blocker
outside any program keeps closure-based release. An issue closed before the
marker existed holds its program dependents until the hook is re-run for it:
`nightgauge hook post-merge --issue <N> --owner <org> --repo <repo> --pr <PR>`.

Items are ordered by board Priority (P0 first, unset last), then repo, then
issue number. Ready, blocked issues no program selects are omitted.

`--json` shape:

```json
{
  "ready_status": "Ready",
  "exclude_labels": ["blocked"],
  "programs": [
    {
      "id": "billing",
      "rank": 1,
      "title": "Customers can pay",
      "selector": "program:billing",
      "repos": ["acme-api", "acme-web"],
      "ready": [
        {
          "ref": "acme/acme-api#11",
          "repo": "acme/acme-api",
          "number": 11,
          "title": "…",
          "status": "Ready",
          "priority": "P0",
          "size": "M",
          "labels": ["program:billing"]
        }
      ],
      "blocked": [
        {
          "ref": "acme/acme-api#12",
          "…": "…",
          "blocked_by": ["acme/acme-api#20", "label `blocked`"],
          "unresolved_dependencies": ["acme/other#5"]
        }
      ]
    }
  ],
  "unprogrammed_ready": [],
  "totals": { "ready": 1, "blocked": 1, "unprogrammed_ready": 0 }
}
```

#### `nightgauge program status` — a program's progress from the forge (Issue #2573)

```bash
nightgauge program status --programs <file> [--id <program>] [--owner <org>] [--project N] [--repos a,b] [--json]
```

Reads the same programs file, repos and boards as `nightgauge next` and
reports, per program in rank order, how many of its issues are open, closed,
validated and dispatchable. A program's issues are every issue its selector
label marks in the repos it covers, in any state, read whole; a repository
that cannot be read fails the report rather than undercounting it.

- `closed` counts every closed issue, including one closed as not planned.
- `validated` counts closed issues that carry the post-merge validation
  marker in a trusted comment (#2574); a comment that cannot be read fails the
  report. An issue closed as not planned, or merged into a red base branch, is
  closed but not validated.
- `dispatchable` is `next`'s Ready list for the program: open, Ready on its
  board, and unblocked under the scheduler's rule. `blocked` lists the
  program's Ready issues that are not, with why.

`--json` shape (an array, one entry per program):

```json
[
  {
    "id": "billing",
    "rank": 1,
    "title": "Customers can pay",
    "selector": "program:billing",
    "repos": ["acme-api"],
    "total": 4,
    "open": 2,
    "closed": 2,
    "validated": 1,
    "dispatchable": 1,
    "dispatchable_refs": ["acme/acme-api#11"],
    "blocked": [{ "ref": "acme/acme-api#12", "…": "…", "blocked_by": ["acme/core#9"] }]
  }
]
```

#### Running a program without an orchestrator session (Issue #2575)

An ordered, multi-repository program runs on the autonomous scheduler and the
post-merge hook alone. No session has to sequence it or vouch for a merge.

Setup:

1. List the program in the programs file that `next` and `program status` read.
2. Label every member issue with its selector (`program:<id>`) in every
   repository it covers.
3. Record order as native `blockedBy` edges, including cross-repository ones.
   A wave boundary is a gate issue that every next-wave issue is `blockedBy`.
   The forge graph is the plan; nothing else sequences the program.

The loop:

1. The autonomous scheduler dispatches each Ready, unblocked member. It reads a
   cross-repository blocker's state in that blocker's own repository.
2. pr-merge runs the post-merge hook in-process. When the merge commit verifies
   green, the hook comments `<!-- nightgauge:validated sha=<sha> -->` on the
   merged issue. A red, pending or unreadable base branch writes nothing.
3. A closed program blocker releases its dependents only when a trusted
   comment carries that marker. A marker pasted by anyone else is ignored, and
   the dependent stays `blocked-by-unvalidated-dep`.

`TestIntegration_Program_TwoRepos_ValidationGated` in
`internal/orchestrator/program_e2e_test.go` covers this chain.

Replacing the earlier bypass script, verb by verb:

| Bypass verb      | Replacement                                                                            |
| ---------------- | -------------------------------------------------------------------------------------- |
| `status`         | `nightgauge program status --programs <file>`                                          |
| `frontier`       | `nightgauge next --programs <file>`                                                    |
| `show`           | `nightgauge program status --id <program>` and the issue's `blockedBy`                 |
| `mark-validated` | `nightgauge hook post-merge --issue N --owner O --repo R --pr P` (marks only on green) |
| `audit-edges`    | Not carried: the forge graph is the plan, with no snapshot to drift from               |

A program issue closed before #2574 carries no marker. Re-run
`nightgauge hook post-merge` for it once its base branch is green. A trusted
`<!-- opencode-program:validated -->` comment left by the retired bypass is
accepted for compatibility, so items it validated keep releasing dependents.
The hook never writes it and reports `present` for such an issue; an untrusted
copy is ignored like any pasted marker.

### PR Stage Runners

`nightgauge pr-stage` is how the extension reaches the deterministic pr-create and
pr-merge runners. See [PR_MERGE_STAGE.md](PR_MERGE_STAGE.md).

```bash
# Run a stage
nightgauge pr-stage create <issue> --repo owner/name [--workdir W] [--json]
# merge updates a PR that is only BEHIND its base, three times per stage run,
# or enqueues it as it is when the base's merge queue accepts it (#4366);
# --branch-updates-used takes the previous result's branch_updates (#4362);
# a BEHIND PR outside --repo is not updated (#4367)
nightgauge pr-stage merge <issue> [--repo owner/name] [--branch-updates-used N] [--workdir W] [--json]

# The time budget derived from pipeline.merge_queue.wait_timeout
nightgauge pr-stage budget [--workdir W] [--json]

# The merge-queue wait recorded for the issue since a Unix-ms instant (#2770);
# the wall-clock budget leaves it out. --json prints {"excluded_ms": n}
nightgauge pr-stage queue-wait <issue> --since-ms <ms> [--workdir W] [--json]

# The PR title, capped at 72 characters; the fallback note goes to stderr
nightgauge pr-stage title <issue> [--workdir W]

# The enqueue review gate; files open findings; read `proceed` from the JSON
nightgauge pr-stage review-gate <issue> [--workdir W] [--json]

# Open or close a review-fix round; `begin` refuses past the cap of two
nightgauge pr-stage review-round begin <issue> [--workdir W]
nightgauge pr-stage review-round end <issue> [--workdir W]

# Whether a re-dispatch can resume at feature-validate, restoring preserved work
nightgauge pr-stage resume-point <issue> [--workdir W]

# Refresh a resumed worktree onto origin/<base> before its stages run (#2962);
# a branch on a merged PR's head is reset to the base, outcome reset_to_base (#4080);
# a commitless branch's overlapping uncommitted work is stashed, outcome set_aside,
# naming the entry in stash and the paths in set_aside (#3669);
# a held index.lock is waited for up to 10 s, then skipped names it, outcome is empty,
# and stash is set if work was already stashed; edits the lock left partly set aside
# or not reapplied, or a merge an earlier run left open with unmerged paths or
# autostashed edits, set stop_reason ([environment-halt]) instead of skipped (#4345),
# as do edits a killed fast-forward left in MERGE_AUTOSTASH with no merge open (#4382);
# a branch with commits needs git 2.38 or later, and skipped says so on an older git;
# exit 0 when it ran, JSON with outcome, merged_pr, stash, set_aside, skipped and stop_reason
nightgauge pr-stage refresh-base <issue> [--workdir W]

# Re-check a stage-declared blocked verdict that names a closed issue or PR (#3618):
# one base refresh; exit 0 with JSON ran, rerun, closed, note, stop_reason, conflict_files
nightgauge pr-stage recheck-blocker <issue> --detail TEXT [--repo owner/name] [--workdir W]

# Run merge-queue recovery (conflict or merge-group code failure) for a refused
# pr-merge; read `outcome`, not the exit code. --repo is the run's repository: a
# merge that recovery re-runs does not update a PR in another one (#4367)
nightgauge pr-stage recover <issue> --reason <text> [--repo owner/name] [--run-id <id>] [--branch-updates-used N] [--workdir W] [--json]
```

`pr-stage recover` reports one of four outcomes, and `action` names the recovery
that ran:

- `recovered`: recovery landed the merge.
- `rewind`: re-dispatch feature-dev on the same branch using `backtrack_signal`. A
  conflict (`CONFLICT_RESOLUTION_NEEDED`) rewinds at most `max_dev_redispatch` times. A
  merge-group code failure (`MERGE_QUEUE_CODE_FAILURE`, `action`
  `merge-queue-code-failure`) rewinds once per failed check per `--run-id`, bounded by
  `merge-queue-code-rewinds-{N}.json` (#3198, #3339).
- `escalated`: recovery could not resolve the refusal: an unresolved conflict
  (`conflicting_files` names the files), a second removal for a check already sent back,
  or a code failure with no `--run-id`.
- `unmatched`: no recovery action applies, or the refusal is a conflict and conflict
  recovery is disabled. `conflict_recovery.enabled` does not gate code failures.

### PR Operations

```bash
# Create a pull request
nightgauge pr create \
  --title "feat(#N): description" \
  --body "..." \
  --head <branch> \
  --base main \
  [--issue <N>] \
  [--run-id <id>] \
  [--draft] \
  [--json]
# --issue appends the pipeline marker
# <!-- nightgauge:pipeline stage=pr-create issue=<N> run=<id> --> to the body;
# --run-id defaults to $NIGHTGAUGE_RUN_ID (unknown run renders as "-").

# Merge a pull request with configurable strategy
nightgauge pr merge [pr-number] \
  --owner nightgauge \
  --repo nightgauge \
  --strategy squash|merge|rebase \
  [--delete-branch] \
  [--issue <N>] [--force] \
  [--json]
# JSON output: {"merged":true,"sha":"<commit-oid>","strategy":"squash","branch_deleted":true}
# On a merge-queue base, each poll that sees the PR queued re-reads the
# pipeline review (the orchestrator's own re-check, #3482), against the issue
# from --issue or the head branch's type/N-slug (neither: no re-check). The
# review already on the PR counts too (no enqueue gate ran). A stop verdict of
# the enqueue gate's rules dequeues the PR, keeps the branch and exits non-zero;
# `file` findings are filed and the wait continues; a failed read never holds.
# The re-check is built on the first queued poll, authenticates as --owner and
# files `file` findings into --owner/--repo. For a repository other than the
# checkout's origin it keeps the review ledger in memory for this run instead
# of the checkout's ledger file for the same issue number (#3670).
# Ahead of the review, each queued poll re-reads the issue state (#3840): a
# CLOSED issue whose PR body still closes it dequeues the PR, keeps the branch
# and exits non-zero with hold_reason "issue-closed"; a failed read never
# holds. Both reads use --owner/--repo, not the working directory's remote:
# {"merged":false,"sha":"","strategy":"squash","branch_deleted":false,"held":true,"hold_reason":"<reason>"}

# Wait for PR CI checks to complete
nightgauge pr ci-wait [pr-number] \
  --owner nightgauge \
  --repo nightgauge \
  [--timeout 600] \
  [--poll 30] \
  [--json]
# JSON output: {"prNumber":42,"state":"SUCCESS","total":5,"completed":5,"successful":5,"failed":0,"pending":0,"elapsedSecs":45,"isTerminal":true,"checks":[...]}

# Detect branch rulesets that would block merge; optionally auto-satisfy
nightgauge pr ruleset-precheck <pr-number> \
  [--owner nightgauge] \
  [--repo nightgauge] \
  [--auto-satisfy] \
  [--json]
# Without --auto-satisfy: detect and report blockers only
# With --auto-satisfy: request Copilot review (idempotent), poll until reviewed or ctx expires
# JSON output: {"blockers":["copilot_code_review"],"base_ref":"main","allowed_to_merge":false,"message":"..."}
```

### Pipeline Operations

```bash
# Run the pipeline (auto-pick or explicit issue)
# Without --auto the queue is memory-only: `run <N>` runs only N and never reads
# or rewrites the checkout's persisted queue. It refuses an issue the daemon or
# another live process is already running, naming its pid (#3937).
nightgauge run [--auto] [--project N]

# Queue management
# Auto-detects type:epic — expands sub-issues instead of queuing the epic itself.
# Refuses, with the reason and remedy, an issue the queue could not run: its
# repository has no checkout in this workspace, it is not on the queue's board,
# or it carries a human-only label. Exit 1 when any issue was refused (#3278).
nightgauge queue add <issue-number>
# An item `queue run` did not run stays listed as `#N (repo) — dropped: <reason>`
# until it is re-added, removed or cleared (#3278).
nightgauge queue list
nightgauge queue clear

# Pipeline status
nightgauge status

# Cost estimation
nightgauge cost --complexity <1-10>

# Recorded cost/duration grouped by change_class
nightgauge cost by-class [--days N] [--since YYYY-MM-DD] [--until YYYY-MM-DD]

# List-price routing cost against realized cost per successful run
nightgauge cost realized [--days N] [--since YYYY-MM-DD] [--until YYYY-MM-DD]
```

When the Nightgauge VS Code extension is open, a pipeline started directly with
`nightgauge run` appears in the Pipeline tree for any locally registered
repository. IPC events remain the primary update path for extension-started
runs. For terminal-started runs, the extension reconciles the repository's
atomic `current-run.json` and `runtime-<issue>.json` snapshots in its pipeline
state directory (`nightgauge layout path pipeline`). It only accepts snapshots
whose repository identity matches the registered root and whose owning process
is alive; stale and unregistered runtime files are ignored.

#### Run Identity Keying (Issue #370 / ADR 017)

**Status: the re-key and the reconciler have landed (ADR 017 steps 0–5).** The
IPC server's runtime registry (`internal/ipc/server.go`, `activeRuntimes`) is
keyed by the caller-minted **run identity**; the issue number survives only as a
derived index. The reconciler (`internal/ipc/pipeline_orphan_reconcile.go`) now
skips on the five-arm liveness ladder, defers its startup sweep 120s and
re-evaluates from scratch, applies the retention table, reaps stale registry
entries, and releases a pause-restore claim by decoding its token.
`pipeline.abandonRun` (step 6), the learning/gate identity threading (step 7),
the pause-restore claim RENAME on the TypeScript side (step 8) and the
legacy-file sweep (step 9) are still outstanding — the rows below marked with
those steps describe the destination, not today's tree. The `resuming-*` rows
below are implemented and tested but production-inert until step 8 mints the
first such file. One population is knowingly uncovered by the ladder's PID arm:
the Codex interactive TUI runs its stage inside a VSCode terminal, and VSCode
exposes no pid for a process running inside one, so a silent Codex TUI session
older than the 30-minute liveness window can be reconciled — see ADR 017 §7.2's
per-population table.

**This ladder is the only scanner that CLOSES a stale run (#427).** A second
closer lived in the extension — `StaleSlotRecoveryService`, which on activation
scanned every worktree for `<worktree>/.nightgauge/pipeline/state.json` (a
pre-ADR-024 in-tree path), looked
for a stage still marked `running`, and "repaired" it. It was inert end to end:
nothing in the tree has ever written that `state.json`, so the scan returned
`[]` on every activation, and its repair built an identity-less
`PipelineStateService` whose `failStage` reached neither the wire (skipped by
the ADR-017 step-4 guard) nor the disk (no local state to fall back on). It was
deleted with #427 along with its `setStageProcessPid` writer stub and the
`process_pid` state field, leaving the extension-host-died-mid-run case to the
ladder above — arm 3 probes the stage child's pid, which arrives over the wire
as `stagePid` and lands on the runtime snapshot via
`RuntimeState.SetStageChild`. Two closers over one condition is the same
single-scanner hazard
[#323](#active-worktree-scanning--single-scanner-contract-issue-323) settled for
worktrees.

One other extension service does poll run state:
`CliPipelineReconciliationService` reads each registered root's
`current-run.json` (in that checkout's `nightgauge layout path checkout`) on a 1s interval and probes the CLI sidecar's pid. It is
DISCOVERY-ONLY — it mirrors `nightgauge run` pipelines into the tree view and
drops the slot when the sidecar's process is gone; it emits no terminal event
and removes no snapshot, so it is not a second reconciler and does not
reintroduce the hazard.

Arm 3 is the arm that scopes this: `stagePid` →
`RuntimeState.SetStageChild` is what keeps a still-working child from being
closed, so the sub-population that carries no obtainable child pid — the Codex
interactive TUI, whose stage runs inside a VSCode terminal — rests on arms 1
and 4. `pipeline.notifyStageAlive` (#431) re-asserts both on real terminal
activity (the TUI launch, each OutputWindow relay, and shell-execution-end
events where VS Code exposes them): it touches the run's lease and re-persists
the snapshot, and changes no stage state. No timer drives it.

**Arm 3 covers the EXTENSION population only.** On the scheduler / CLI path the
snapshot's `PID` is **0 while a stage runs, by design (#534)**: the orchestrator
now persists at each stage's start as well as its completion, and the stage-start
write clears the pid first, because the only pid the runtime holds at that moment
is the previous stage's already-exited child — republishing it would hand this
ladder a dead pid with a fresh mtime. `SetProcess` writes the live child in
memory and `internal/execution` contains no `Persist` at all, so no live pid has
ever reached disk on this path. Scheduler-path runs are carried by arm 2
(`Scheduler.IsRunLive`); `nightgauge run` under a separate `serve` daemon has
neither arm 1 nor 2 and is therefore carried by arm 4's stage-boundary lease
alone — which #534 refreshes twice as often but does not make continuous. See
ADR 017 §7.2's per-population table and #555.

See
[docs/decisions/017-runtime-identity-keying.md](decisions/017-runtime-identity-keying.md)
for the full decision, the refuted alternatives and their probe evidence.

What the key WAS, and why it had to change: `fmt.Sprintf("%d", p.IssueNumber)`
at all seven key-construction sites (the struct comment claimed
`"repo#issueNumber"` and was never true). An issue number is not an identity: it
is shared by every dispatch of that issue, by every repo in a multi-repo
workspace that numbers an issue the same, and by the zombie of a force-cleared
run that unwedges later. The consequences are catalogued under
[Force-Clear Terminal Bookkeeping](#force-clear-terminal-bookkeeping-issue-307).

ADR 017 decides:

| Concept              | Today                                                                | After #370                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                     |
| -------------------- | -------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| Registry key         | `"{issue}"`                                                          | `run_id` — a **locally** minted UUIDv7 that **is** `RuntimeState.RunID` and **is** the #307 dispatch generation. A platform `RemoteRunID` never seeds it; it stays a correlation attribute                                                                                                                                                                                                                                                                                                                                     |
| Who mints            | the server, lazily, on any `notifyStageTransition` miss              | the **dispatcher**, before any I/O; the server never mints, and the value is validated against a canonical-UUIDv7 regex before it becomes a map key, a filename component, or a trace path                                                                                                                                                                                                                                                                                                                                     |
| Handshake            | none (identity is a server-side side effect)                         | `run_id` on every `pipeline.*` call — re-asserted, never latched on `initialized`                                                                                                                                                                                                                                                                                                                                                                                                                                              |
| Unknown identity     | mint a new one (identity laundering)                                 | **verb class is decided before any registry is consulted**: run-progress and terminal verbs **adopt** (via a per-id singleflight, rehydrating from a non-terminal snapshot); administrative verbs adopt through the **same** singleflight but only an **existing** snapshot and without refreshing liveness — they never invent a target; terminal and administrative verbs against a **scheduler-owned** run are refused `run_wrong_owner`                                                                                    |
| Terminal write       | `delete` + `os.Remove` keyed by issue, after seconds of unlocked I/O | claim under the lock — resolving/adopting **before** the critical section opens and calling the state layer's `…Locked` variants inside it, because Go mutexes are not reentrant — replaying #309's execution paths, then latching **both** the registry entry and the persisted `RuntimeState.Terminal` → work unlocked → **compare-and-delete** → seal-and-remove under the run's own mutex. `Persist` holds that mutex across its write and refuses a sealed runtime, so an in-flight persist cannot resurrect the snapshot |
| Snapshot file        | `runtime-{issue}.json`                                               | `runtime-{issue}-{runId}.json`; `current-run.json` gains `run_id` so the extension's CLI-run reconciler can still find it                                                                                                                                                                                                                                                                                                                                                                                                      |
| Issue number         | the key                                                              | a **derived index** for lookup and UX, ranked by `LastSeen`; two runs of one issue coexist                                                                                                                                                                                                                                                                                                                                                                                                                                     |
| Reconcile skip (#44) | `skipIssue` — "this issue has an entry"                              | `skipRun` — "this **run** is live", on a five-arm ladder: the IPC registry's non-terminal entry with a fresh `LastSeen`, `Scheduler.IsRunLive`, the snapshot's own live `PID` (extension-path runs report their stage child's pid over the wire, so the arm exists for them too), the snapshot's file age, and the startup grace window. Every arm can only produce a **skip**, never a close, and the ADR carries a per-population table of which arms actually carry which runs                                              |
| Startup reconcile    | runs inline in `Server.Run`, before any client can reconnect         | **deferred 120s and re-evaluated**: the client auto-restarts the Go backend under a surviving extension host, so an inline sweep terminated every live extension-path run and deleted its crash snapshot. Terminal snapshots are still removed immediately                                                                                                                                                                                                                                                                     |
| Force-clear → Go     | no runtime IPC call at all                                           | `pipeline.abandonRun {runId, repo, issueNumber, reason}` — terminates the **dispatch**: emits the terminal `pipeline_done` and frees local bookkeeping, but leaves the run adoptable so a late honest completion still books under its own identity                                                                                                                                                                                                                                                                            |
| Retention            | none                                                                 | one disposition table per snapshot state: terminal claim, reconciler emit-and-remove, no-emit removal of terminal snapshots and of abandoned snapshots **past** the liveness window (a fresh abandoned run keeps its crash snapshot — its dispatch is abandoned, the run may still be streaming), and a 14-day cap — **removal never gated on the platform**, so a local-only workspace collects too                                                                                                                           |
| Pause-restore        | prompt reads the snapshot and resumes; nothing consumes the file     | resume must first win an **atomic rename** to `resuming-{issue}-{runId}.{token}.json`, so two extension hosts cannot resume one run id; the token is a UUIDv7 minted at claim time and the claim is aged from it — never from the file's mtime, which `rename(2)` does not update — and a released claim never renames back over an occupied canonical name                                                                                                                                                                    |
| `LoadPersistedState` | `(stateDir, issueNumber)`                                            | `(stateDir, runID)` + `FindPersistedStatesForIssue(stateDir, issueNumber)`                                                                                                                                                                                                                                                                                                                                                                                                                                                     |
| Stage env            | no run id                                                            | `NIGHTGAUGE_RUN_ID` exported by the adapter stage-env builders and by `SkillRunner`, so `nightgauge gate verify --record` and the SDK trace recorder are **handed** the identity instead of guessing it                                                                                                                                                                                                                                                                                                                        |

The wire change bumps `ProtocolVersion` 1 → 2, and ADR 017 specifies the
hard-fail rather than assuming one exists: on a mismatch the TypeScript client
disconnects, raises a blocking modal, and rejects every later call with
`protocol_mismatch`. Per the pre-customer no-compat rule the issue-keyed paths
are deleted outright.

**Legacy `runtime-{N}.json` files are abandoned unswept — there is no Go sweep
(#381).** ADR 017's Migration section planned a one-shot reconcile-then-delete
pass inside `Server.Run`, and this table used to describe it as shipped. It was
never built: #370 closed without step 8, and the ADR's follow-up row L-1 (remove
the sweep one release later) was therefore filed against something that does not
exist. #381 re-decided the arc and chose abandonment, because the sweep's whole
justification was avoiding phantom `running` rows across an upgrade and there
has never been a release to upgrade from — the tag lineage is `v0.2.0-rc.*` with
zero published releases, so no installed build ever wrote the legacy name.

What that leaves, and it is deliberate:

- **Go never reads or deletes a legacy file.** `state.ParseSnapshotFilename`
  matches the new scheme only, and says so at its definition
  (`internal/state/snapshot_file.go`). A legacy file is not a run this tree can
  reason about, so it is not one Go acts on.
- **The extension's activation sweep is still the only thing that touches a
  legacy name**, gated by name first in `runtimeSweepVerdict`
  (`packages/nightgauge/src/utils/runtimeStubSweep.ts`):
  `LEGACY_RUNTIME_FILE` is the only pattern it may delete, and a new-scheme name
  is kept whatever its body says. The ADR's claim that this filter was "narrowed
  to the new-scheme regex" describes the plan, not the tree.
- **The race the ADR worried about cannot occur**, because the second sweep was
  never built. Nothing orders two sweeps when there is one.

#### `cost realized`

Compares what routing assumes a run costs with what it cost (#55), in total
and per successful run:

- **List price** prices every stage's input (fresh, cache read and cache
  write) at the routed model's full input rate, plus output, for the first
  attempt only, with no handoff cost.
- **Realized** is the recorded cost (cache tokens at their own rates, every
  attempt) plus the `estimated_cold_start_usd` of each session-lineage
  handoff, which is also broken down by reason.

Failed runs count toward the totals but not the per-success denominator. A
stage the registry cannot price is counted in `unpriced_stages`, which makes
the list total a floor.

`review_usd` is what the runs' reviewer processes cost. Neither total includes
it. A reviewer with no known cost is counted in `unpriced_reviews`, which makes
`review_usd` a floor. Runs recorded before the figure existed add nothing to it.

```bash
nightgauge cost realized
nightgauge cost realized --days 90 --json
```

Flags are those of `cost by-class`.

#### `cost by-class`

Reads the recorded pipeline run history and reports cost (p50/p95/mean) and
duration (p50/p95) grouped by the authoritative `change_class` recorded on each
run (#4129). This is the measurement loop that shows trivial changes (docs/config)
cost less than source changes. Runs recorded before the `change_class` field
existed bucket under `unknown`.

```bash
# Default: last 30 days, human-readable table
nightgauge cost by-class

# Wider window, machine-readable
nightgauge cost by-class --days 90 --json

# Explicit date range (--since overrides --days)
nightgauge cost by-class --since 2026-01-01 --until 2026-06-30 --json
```

**Flags:**

- `--days N` — look back this many days of run history (default: `30`)
- `--since YYYY-MM-DD` — start date; overrides `--days` when set
- `--until YYYY-MM-DD` — end date
- `--json` — output JSON (default: human-readable table)
- `--workdir PATH` — project root (default: current working directory)

**JSON output schema:**

```json
{
  "v": 1,
  "runs_analyzed": 42,
  "classes": [
    {
      "change_class": "docs_only",
      "runs": 12,
      "cost_p50_usd": 0.0312,
      "cost_p95_usd": 0.0688,
      "cost_mean_usd": 0.0401,
      "duration_p50_ms": 84000,
      "duration_p95_ms": 142000,
      "total_cost_usd": 0.4812,
      "unstamped_runs": 0
    }
  ]
}
```

`unstamped_runs` (#585, #588) counts runs in the bucket whose recorded cost
includes at least one stage priced against an unresolvable (provider, model)
pair — a placeholder `$0`, not a genuinely free run. The cost fields above
still sum/average these runs (excluding them would just undercount real spend
elsewhere), so a non-zero `unstamped_runs` means the bucket's
`cost_mean_usd`/`cost_p50_usd`/`cost_p95_usd` are a floor rather than a fully
priced figure — check this before trusting the average.

A stage that dispatches **no model at all** is not unstamped (#890). The
`pipeline-start`/`pipeline-finish` bookends and the deterministic execution
paths of `pr-create`/`pr-merge` run compiled Go, spend no tokens, and cost an
exact `$0`; nothing was looked up, so the pricing registry did not miss. Those
stages record `cost_source: "deterministic"` in the per-stage history and leave
`cost_unstamped` unset — the same carve-out the flag already makes for a
genuinely free local-model run. Before #890 they
priced through the unresolvable `(anthropic, "")` pair and were flagged, and
because at least four of them appear in every run, the run-level OR was true
for **every** run ever recorded: `unstamped_runs == runs` in every bucket, and
the paragraph above disqualified every statistic the command produced. Records
written before #890 keep the old flag; the fix applies from the next run
forward.

The label is what keeps "ran nothing" distinguishable from "ran something we
could not price" — the two must never collapse into a bare `$0`. The run-level
OR itself is unchanged and deliberately so: one genuinely unpriceable stage
still taints the whole run.

See [GATE_RELAXATION.md § "Measuring pipeline cost"](GATE_RELAXATION.md#measuring-pipeline-cost-nightgauge-cost-by-class)
for how this proves the fast-track win.

#### `pipeline batch-failures`

Extracts pipeline failure rows from the checkout's `batch-state.json`
(`nightgauge layout path checkout batch-state.json`) AND `history/*.jsonl` in
the clone's pipeline state directory (`nightgauge layout path pipeline`), with a
context-files fallback.
Replaces ~150 lines of inline Python in `skills/nightgauge-retro/SKILL.md`
Phases 2.1, 2.2, and 2.4 (audit row B29).
A history record booked as a partial-delivery no-op (`outcome: cancelled`,
`outcome_type: no_op`) is not a failure row (#3487).

```bash
# Default: scan current working directory
nightgauge pipeline batch-failures --json

# Explicit workdir + filters
nightgauge pipeline batch-failures --workdir /path/to/repo --json
nightgauge pipeline batch-failures --since 2026-04-01 --json
nightgauge pipeline batch-failures --issue 3087 --json
nightgauge pipeline batch-failures --all-failures --json
```

**Flags:**

- `--workdir PATH` — project root (default: current working directory)
- `--issue N` — filter to a single issue number (`0` = all)
- `--since YYYY-MM-DD` — lower bound for history JSONL filenames; ignored
  for `batch-state.json` and context-files (no per-row date)
- `--all-failures` — disable `--since` for history (collect all dates)
- `--json` — output JSON (default: human-readable)

**Exit codes:** `0` extract completed (zero rows is not an error); `2` hard
error.

**JSON output schema** (stable v1):

```json
{
  "v": 1,
  "filters": {
    "issue": 0,
    "since": "2026-04-01",
    "all_failures": false,
    "workdir": "/path/to/repo"
  },
  "batch": {
    "batch_status": "partial",
    "batch_started_at": "2026-05-01T12:00:00Z",
    "batch_updated_at": "2026-05-01T13:00:00Z",
    "total_issues": 5
  },
  "batch_failures": [
    {
      "issue_number": 3087,
      "title": "feat: ...",
      "status": "failed",
      "completed_stages": ["pipeline-start", "issue-pickup"],
      "failed_stages": ["feature-planning", "feature-dev"],
      "duration_ms": 480000,
      "token_usage": {},
      "source": "batch-state"
    }
  ],
  "history_failures": [
    {
      "issue_number": 152,
      "title": "feat: ...",
      "outcome": "failed",
      "started_at": "2026-03-31T21:39:23Z",
      "total_duration_ms": 4242109,
      "stage_failures": { "pr-merge": "failed" },
      "estimated_cost_usd": 1.23,
      "source": "history"
    }
  ],
  "context_failures": [
    {
      "issue_number": 100,
      "has_dev_context": false,
      "source": "context-files",
      "inferred_failure": "no pr context found — pipeline likely did not complete"
    }
  ],
  "skipped_records": 0,
  "warnings": []
}
```

The `batch` block is `null` (omitted) when `batch-state.json` is absent.
`source` values: `"batch-state"` | `"history"` | `"context-files"`.

Used by `skills/nightgauge-retro/SKILL.md` Phases 2.1, 2.2, and 2.4.

### Data Layout (Issue #2037 / ADR-024 § 7)

Per-clone data lives in the git directory, not the working tree:
`<git-common-dir>/nightgauge/{pipeline,plans,retros,logs}` (for a normal clone
`.git/nightgauge/<class>/`; a linked worktree resolves to the main clone's, so
every checkout shares it). Git never tracks its own directory, so none of it can
be committed. The binary is the one path source: skills, scripts and docs ask
`nightgauge layout` for these paths instead of hard-coding them, and agents
never write under the git directory by path — they hand content to
`layout write` or `layout append`, which write through the resolver. See
[ADR-024 § 7](decisions/024-data-and-state-layout.md#7-per-clone-and-per-checkout-data).

Per-checkout data lives in each checkout's own git directory:
`<git-dir>/nightgauge-worktree/` (`.git/nightgauge-worktree/` for the main
checkout; a linked worktree has its own under
`.git/worktrees/<name>/nightgauge-worktree/`, deleted with the worktree). It
holds every unkeyed singleton — `current-run.json`, `run-state.json`,
`batch-state.json`, `queue-state.json`, the hooks' `PLAN.md` fallback, the
serve lease `serve.lock` and `go-backend.log` — and the per-checkout runtime
state: `attention-coverage.json`, `autonomous/`, `health/`,
`graph/`, `containment/`, `notifications/`, `skills/`, `triage/`,
`focus.yaml`, `performance-mode.yaml`, `careful.lock` — and the rest of the
unkeyed runtime files: `.refresh-trigger`, `complexity-model.yaml` and its
`complexity-model.lock`, `outcome-recovery.jsonl`,
`cross-project-patterns.json`, `saved-queries.yaml`, `audit-queue.json`,
`scope-drift-stats.json`, `doc-snapshots/`, `release-watch/`,
`improvement-runs/`, `analysis/`, `brownfield-history/` (the brownfield
assessment snapshots), `session-handoff.md` and
`doctor/automation-pauses.json`. Generated reports (`health-report.json`,
`security-audit.json`, `modernization-plan.json`, `dep-modernize-report.json`,
`test-scaffold-report.json`, `backlog-*.md`) go in its `reports/`. Address it
as the `checkout` class.

```bash
# Print the whole layout for the repository at --workdir (default: cwd)
nightgauge layout
nightgauge layout --workdir /path/to/repo
# → { "schema_version": 2, "root", "git_common_dir", "git_dir", "clone",
#     "pipeline", "plans", "retros", "logs", "checkout", "state", "cache",
#     "runtime" }

# Absolute path of a class directory, or of a file in it (creates nothing
# beyond the clone directory)
nightgauge layout path pipeline
jq . "$(nightgauge layout path pipeline issue-42.json)"
jq . "$(nightgauge layout path checkout run-state.json)"

# Write stdin (or --from FILE) to a file in a class directory; prints the path
jq -n '{issue_number: 42}' | nightgauge layout write pipeline issue-42.json
nightgauge layout write plans 42-add-widget.md --from /tmp/plan.md

# Append stdin (or --from FILE); creates the file and its parents when absent
echo '{"event":"x"}' | nightgauge layout append pipeline history/events.jsonl
echo '{"score":82}' | nightgauge layout append checkout health/trends.jsonl
```

| Subcommand                                   | Behaviour                                                                                                                                                                                                                                    |
| -------------------------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `layout [--workdir DIR]`                     | Prints the resolved layout as indented JSON. `git_dir` and `checkout` belong to this checkout (a linked worktree's differ from the main checkout's); `state`, `cache` and `runtime` are the per-user machine roots (`""` when unresolvable). |
| `layout path <class> [name]`                 | Prints the absolute path of the class directory, or of `name` inside it. Read files at this path.                                                                                                                                            |
| `layout write <class> <name> [--from FILE]`  | Replaces `name` atomically (temporary file + rename, so a reader never sees a partial file), creating parents, and prints the path written.                                                                                                  |
| `layout append <class> <name> [--from FILE]` | Appends to `name`, creating the file and its parents when absent, and prints the path written.                                                                                                                                               |

Classes are `pipeline`, `plans`, `retros` and `logs` (per clone) and `checkout`
(this checkout's `<git-dir>/nightgauge-worktree`). `name` may contain
subdirectories (`history/2026-09-29.jsonl`, `health/trends.jsonl`) but never
`..` or an absolute path; writes are confined to the class directory and refuse
a symlink out of it.
Every subcommand accepts `--workdir`. Outside a git repository each one fails
with `not a git repository`; nothing is redirected into the working tree.

### Run-State Operations (Issue #3238)

Manages the durable pipeline lifecycle record `run-state.json` in the
checkout's directory (`nightgauge layout path checkout run-state.json`). Single
source of truth for
running / paused / completed / discarded / aborted state. See
[docs/PIPELINE_STATE_SCHEMA.md](PIPELINE_STATE_SCHEMA.md) for the full
schema, lifecycle diagram, and recovery decision tree.

```bash
# Print the current run-state as JSON (or {} when absent)
nightgauge run state get

# Privileged: write a state record (used by tests + recovery flows)
nightgauge run state set --state running --issue 42 --branch feat/x
nightgauge run state set --state paused --reason "user clicked stop"
nightgauge run state set --state aborted --reason "crash" --recoverable

# Transition paused → running and print the resume_from_stage
nightgauge run state resume

# Discard: archive context files, remove worktree, delete branch
nightgauge run state discard --reason "user discard" --repo /path/to/repo

# Detect what the orchestrator should do at start
nightgauge run state detect --branch feat/x --issue 42
# → { kind: "fresh" | "paused" | "aborted" | "running" | "orphaned",
#     choices: [...], state: {...} }
```

The `detect` subcommand is what the autonomous orchestrator calls before
claiming an issue: on `paused`, it logs and skips. The user-driven runner
surfaces `choices` as a quick-pick dialog for the recovery UX (Gap 2).

### Trace Operations (Issue #179 / ADR 013)

Deterministic readers over the per-run lifecycle decision trace — one
append-only JSONL per run at `trace/<run_id>.jsonl` in the clone's pipeline
state directory, capturing every stage boundary and every decision with its rationale and
rejected alternatives (model routing, change-class/fast-track, stage skips,
escalations, backtracks, recovery retries, gate results, outcome). The
scheduler emits events fail-open during execution; a trace-write failure never
fails a stage. The event fields and CLI JSON output are the public schema
contract.

```bash
# List every traced run for an issue, oldest first (#1283)
nightgauge trace list 179
nightgauge trace list 179 --json

# Show a run's ordered decision timeline (issue number or run id)
nightgauge trace show 179
nightgauge trace show 01890a5d-ac96-774b-bcce-b302099a8057
nightgauge trace show 179 --json

# Export one joined document: trace events + V3 RunRecord + exit records +
# issue_runs + merge + survival, ordered by (ts, producer, seq). Indented by default; --json for compact.
nightgauge trace export 01890a5d-ac96-774b-bcce-b302099a8057 --json
```

The trace is the source of record for **decisions**; outcomes and forensics
stay in the history and exit-records stores, joined by the shared `run_id`
(UUID v7). `trace show <issue>` resolves the most recent traced run for that
issue; `trace list <issue>` lists every run, ordered by first-event time.
Runs pre-dating trace capture simply have no file — consumers degrade to
stage-level data.

`trace export` also anchors the run in its issue's decision chain (#1283).
`issue_runs`, `merge` and `survival` are always present, each with `status`
(`joined` or `unavailable`) and a `reason` when unavailable. `merge` and
`survival` come from the survival record the post-merge hook writes: the record
for the same issue and repo whose `merged_at` falls between the run's first
event and 30 minutes after its last. The earliest match wins. The join is offline. The
merge actor (`merged_by`) is the forge's PR `mergedBy`, captured at merge time.
A merge-queue merge reports the actor that enqueued the PR. Records written
before capture report `merged_by_status: unavailable`; the actor is never
inferred.

### Attention Operations

_ADR 015 (DecisionRequests) · Epic #88 (repo-scoped attention)._

Readers and lifecycle operations over the Action Center's local-first
`DecisionRequest` store at `STATE/attention/<workspace-key>/` — one store per
workspace, shared by every checkout of it (the manifest root, the repositories
its `.vscode/nightgauge-workspace.yaml` lists, and their linked and pipeline
worktrees), so the daemon's platform bridge syncs a card whichever checkout
raised it, and never a card from another workspace on the same machine (#3453).
The key is a hash of the canonical workspace root, never the path. A
per-checkout store an older build left in `.git/nightgauge-worktree/attention/`
is migrated into it on first use. It is the record the pipeline creates when it needs a human decision at a dead end that is otherwise silent
or one-way. The Go binary is the single authoritative writer; surfaces never
write these files directly.

```bash
# Read the inbox
nightgauge attention list                    # open requests, most-severe first
nightgauge attention list --json
nightgauge attention show <id>

# Resolve — terminal, applies one of the request's declared options
nightgauge attention resolve <id> --option <option-id> [--steer "..."]

# Non-terminal lifecycle operations (issue #92)
nightgauge attention ack <id>                # clears the badge, keeps the card
nightgauge attention mute <id>               # silence until the CONDITION changes
nightgauge attention unmute <id>

# Evaluate a repo's standing blockers with NO run in flight (issue #89)
nightgauge attention sweep --repo octocat/acme-web
nightgauge attention sweep --repo octocat/acme-web --json
nightgauge attention sweep --repo octocat/acme-web --strict

# Print this workspace's store directory, STATE/attention/<workspace-key> (#3453)
nightgauge attention path
```

**CLI `resolve`/`show` reach a co-located daemon over a workspace-scoped Unix
socket when one is running (#263).** `nightgauge serve` additionally listens
on `<RUNTIME>/<key>.sock` (mode `0600`; ADR-024 § 10, #2039) alongside its
existing stdio JSON-RPC loop for the VSCode extension. `RUNTIME` is
`NIGHTGAUGE_RUNTIME_DIR`, else `$XDG_RUNTIME_DIR/nightgauge`, else
`<os.TempDir()>/nightgauge-<uid>`; `<key>` is the first 12 hex characters of
the SHA-256 of the canonical workspace root. The directory must be a 0700,
non-symlink directory owned by the current user or the socket is not bound.
`serve` exports `NIGHTGAUGE_DAEMON_SOCKET` to its children, which dial it in
preference to the computed path. A standalone terminal `attention
resolve` first dials that socket with a short (300ms) timeout:

- **Daemon reachable**: the call runs through the daemon's full
  `Server.ExecuteVerb`, the same path the VSCode extension's click-to-resolve
  already uses — all registered verbs, not just the CLI's local subset.
- **Daemon unreachable**: falls back to the CLI's local, file-based
  `cliVerbExecutor`, which executes only `noop`, `budget.raiseCeiling`,
  `run.retryWithEscalation`, `doctor.applyRemedy`, `doctor.recheck` and
  `providerKey.choose` directly. Any other verb fails with a
  non-retryable error naming the missing daemon and the exact fix
  (`nightgauge serve`) — retrying the identical command without starting a
  daemon first cannot succeed.

`attention show` mirrors this: each option is annotated
`— unavailable from this CLI: start the daemon with 'nightgauge serve' to
enable` when it binds a verb outside the CLI's local subset AND no daemon is
reachable. `internal/attention.IsCLIExecutableVerb` names that local subset.

Out of scope: cross-machine/cross-workspace daemon discovery, push/subscribe
traffic over the socket (live events stay stdio-only, extension-only), and
Windows support (`net.Listen("unix", ...)` is POSIX-only — Windows keeps
today's "no daemon reachable" fallback, no regression).

**`ack` and `mute` are lifecycle operations, not registry verbs.** Resolving is
terminal, so binding mute to an option would end a card whose condition is still
true. A muted card stays in the inbox at its severity — muting is not resolving,
and the mute is pinned to the condition's fingerprint rather than to a timer, so
it drops the moment the condition itself changes.

**`sweep` flags:**

| Flag        | Default | Description                                                   |
| ----------- | ------- | ------------------------------------------------------------- |
| `--repo`    | —       | Repo to sweep as `owner/name` (required)                      |
| `--workdir` | cwd     | Project root                                                  |
| `--json`    | `false` | Emit the sweep result as JSON                                 |
| `--strict`  | `false` | Exit non-zero when a producer failed or the sweep was skipped |
| `--timeout` | `30s`   | Deadline bounding the sweep's forge traffic                   |

The sweep **reconciles rather than appends**: it raises what is newly true,
refreshes what is still true without re-alerting, and auto-resolves what is no
longer true. Running it twice over an unchanged repo is a no-op the second time,
which is why it is safe to invoke on activation, on a view refresh, on a timer,
and after a run terminates rather than running as a daemon.

Degradation is asymmetric on purpose. A single producer's error drops that
producer from the reconciliation so its cards are left untouched; an auth,
permission, rate-limit, or deadline failure skips the **whole** sweep, because a
partial view must never drive an auto-resolve. Both paths exit `0` unless
`--strict` is passed — a sweep failure must not be fatal to whatever invoked it.

**Sweep JSON schema (`sweep.Result`):**

| Field         | Type   | Description                                                                                             |
| ------------- | ------ | ------------------------------------------------------------------------------------------------------- |
| `repo`        | string | The swept repo                                                                                          |
| `sweep_id`    | string | Trace id, present only when reconciliation changed something                                            |
| `skipped`     | bool   | The sweep declined to reconcile at all (degraded path)                                                  |
| `skip_reason` | string | One-line explanation of a skip                                                                          |
| `evaluated`   | array  | Producers that observed the repo successfully                                                           |
| `failed`      | object | Producer name → error; their cards were deliberately left alone                                         |
| `reconciled`  | object | `created` / `updated` / `refreshed` / `suppressed` / `auto_resolved` counts plus per-condition outcomes |

**Registered repo-scoped producers:**

| Producer                | Raises when                                        | Severity         |
| ----------------------- | -------------------------------------------------- | ---------------- |
| `default-branch-health` | A required check is failing on the default branch  | `blocking_fleet` |
| `default-branch-health` | Only non-required checks are failing on it (#1250) | `fyi`            |
| `human-gate`            | An open PR is green and blocked on a person        | `blocking_run`   |

Adding a producer is one self-contained file and requires no change to the
sweep — see [ATTENTION_PRODUCERS.md](ATTENTION_PRODUCERS.md).

**IPC methods** (consumed by the VSCode extension, which shares the daemon's
store so a sweep's writes reach every subscribed surface):

| Method                  | Purpose                                                                   |
| ----------------------- | ------------------------------------------------------------------------- |
| `attention.list`        | List requests for the workspace                                           |
| `attention.resolve`     | Apply a declared option (terminal)                                        |
| `attention.acknowledge` | Mark seen without resolving                                               |
| `attention.mute`        | Silence until the condition changes                                       |
| `attention.unmute`      | Restore alerting                                                          |
| `attention.sweep`       | Evaluate repos; returns `busy` rather than duplicating an in-flight sweep |
| `attention.raise`       | Raise a RUN-SCOPED request from a closed producer allowlist (see below)   |

#### `attention.raise` — run-scoped producers off the Go path (issue #305)

Every run-scoped producer used to hang off the Go scheduler, and the IPC surface
had no verb to raise a request. Extension-path runs — the operating mode for the
overwhelming majority of dispatches — therefore produced **zero** run-scoped
Action Center cards by construction: a budget-ceiling stop, a branch-protection
block, or an abandoned dispatch was detected, logged, and dropped. Fleet-scoped
producers were unaffected because they route through `autonomous.complete` → Go.

`attention.raise` closes that, without a second attention system. The handler
builds the card with the **same exported builders the Go scheduler calls**
(`orchestrator.BuildBudgetCeilingHit`, `BuildBranchProtectionBlock`,
`BuildAbandonedDispatch`) and writes it through the **same** single authoritative
store, so dedup by `idempotency_key`, standing-fingerprint semantics, the
journal, the `attention.event` push, and resolve/verb execution are all
inherited.

**Closed producer, typed scalars — a security boundary, not a style choice.**
The params carry a producer id plus scalars; there is no options array, no verb,
and no args map. Card options are **executed** by the daemon on resolve, and
`ValidateOption` re-checks that a verb is registered but not that a producer was
_entitled_ to offer it against a particular target. A free-form raise would let
any process with socket access mint a legitimate-looking card offering
`issue.close` or `budget.raiseCeiling` on an arbitrary issue and wait for the
operator to click it.

| Producer             | Required params                            | Notes                                                                                                                                                                                                                                 |
| -------------------- | ------------------------------------------ | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `budget-ceiling`     | (none beyond repo/issue)                   | Both numbers are derived daemon-side — see "No money crosses this wire" below. No card option can be given a caller-chosen magnitude                                                                                                  |
| `branch-protection`  | `pr`, plus the raw `gh pr view` projection | The daemon classifies with `stages.Decide` and uses ITS reason string — prose never crosses the wire. In-flight CI is excluded first (see below)                                                                                      |
| `abandoned-dispatch` | `situation`                                | Extension-only by design: there is no Go force-clear funnel. Raised from `ConcurrentPipelineManager.forceClearStuckSlots` (#307) when the dispatch reported no outcome. `situation` is a closed enum selecting PROSE only — see below |

**The repo must be one this daemon has configured.** `attention.raise` rejects a
repo absent from the client resolver's registry. Dedup is per
`(producer, repo, issue)`, so without that check a caller could fill
the `attention/` store with plausible cards naming repos the workspace has
never heard of. **The bound is on the repo only** — the issue number is
validated as positive but not as existing, so the key space is still unbounded
in that dimension and card injection is reduced, not closed. See
[ADR-015 §N](decisions/015-decision-requests.md) for the full trust boundary and
its residual exposure.

**No money crosses this wire.** The allowlist bounds _which_ operation a card
may offer; it says nothing about that operation's _magnitude_. The
`budget-ceiling` card's primary option is `budget.raiseCeiling`, whose
resolution writes `budget-override.json` to the pipeline state directory, which
`orchestrator.PipelineBudgetCeilingUSD` takes as `max(config, override)` — a
workspace-global spend control. So both inputs behind that offer are read
daemon-side:

- the **enforced ceiling** from `orchestrator.PipelineBudgetCeilingUSD`, the
  same in-process read `scheduler.go` performs;
- the **spend** from the run's own recorded `RuntimeState` (the live
  `activeRuntimes` entry, or the persisted `runtime-{N}.json`), subject to two
  corroboration rules that stop the raise path from minting the state it is
  checked against:
  1. the record's repo must **equal** the raise's repo — an empty one
     corroborates nothing, because `pipeline.notifyStageTransition` seeds
     `rt.Repo` only when the caller sends it, and the map is keyed by bare issue
     number ([#370's re-keying target](#run-identity-keying-issue-370--adr-017)
     — ADR 017 keeps both corroboration rules verbatim and resolves the run
     through the issue index rather than letting a raise name one by id);
  2. the figure is summed over `CompletedStages` the daemon watched **begin** —
     entries carrying the `StartedAt` stamp that only a `running` transition's
     `BeginStage` writes — never off the `TotalCostUSD` accumulator. A
     created-on-miss terminal transition books a stage with a zero `StartedAt`,
     so a run minted in a single `notifyStageTransition` call corroborates
     nothing.

When the daemon has **no record** of that run's spend, the card is still raised
— staying silent would reintroduce the hole this verb closes — but **without**
the `raiseCeiling` option: an operator is told their run stopped on budget, and
is not offered a one-click workspace write whose amount nothing corroborates.

**The remedy has to work on the receiving path too.** A ceiling raised from a
card was inert in extension mode until `getPipelineCeilingConfig` learned to
read `budget-override.json` with the same `max(config, override)` rule Go uses.
Before that, resolving the card wrote a file only Go read, the re-dispatched
extension run enforced the old ceiling, tripped the same between-stage check,
and re-raised the same `idempotency_key` — one more ceiling of tokens spent and
no signal that the click had done nothing.

**And both sides must agree about WHICH file.** The agreement is **per repo**:
`budget-override.json` is written under the card's own repo root
(`Server.repoRoot(context.repo)` — the same registry that scopes
`runtime-{N}.json`, #215/#307) and read under the run's own repo root
(`HeadlessOrchestrator.getRunRepoRoot()`, pinned per slot from the resolved
`WorktreeManager`). Using `s.workspaceRoot` for the write was a second inertness
bug in waiting: that field is a mutable pointer to whichever repo owns the
focused editor (`workspace.setRoot` ← `resolveActiveRepository`), so in a
multi-repo workspace the override landed wherever the operator happened to be
looking, while the extension read `workspaceFolders[0]`. An override raised for
repo A moves A's ceiling and leaves B's alone — by design, and asserted on both
sides.

**In-flight CI is not branch protection, and `Decide` alone cannot tell you
that.** The Go pr-merge runner's pending-CI arm lives outside the matrix:
`DeterministicRunner.Run` tests `stages.MergeBlockedByPendingCI` first, waits
out a bounded CI budget, and on exhaustion punts `ci-wait-timeout` — a reason
`IsBranchProtectionPunt` deliberately does not match. `attention.raise` applies
the same exported predicate before classifying, because pr-merge starts
immediately after pr-create and on repos whose CI takes minutes the first
snapshot is routinely `BLOCKED`/`UNSTABLE` with checks still queued (#297) —
or, seconds earlier, with **no check run created at all**, which the predicate
also reads as CI not started (#1027; the runner bounds that case and punts
`no-checks-created`, another reason the branch-protection matcher ignores).
Without the exclusion those runs got a `blocking_run` card with a 48-hour TTL
telling the operator to fix a check that was about to go green on its own. This
also means `checks[].conclusion` must reach the daemon un-coerced: `""` is how
an in-flight check is spelled, and a placeholder in its place is a lost signal.

**Every raiseable producer is EVENT-shaped**, enforced by
`TestNoRaiseableProducerIsStandingWithoutRetraction`. Standing carries a
retraction contract (a fingerprint that moves plus an `AutoResolveUnobserved`
call at the end of a scan) that a one-shot raise from a surface cannot satisfy;
declaring it inherits §M suppression that can never lapse, so the first human
resolution silences that `idempotency_key` forever. Repeat observations still
collapse onto one card — that is `Raise`'s open-record dedup, not standing.

`runId` is supplied by the **caller**, deliberately: resolving it daemon-side
from the runtime registry would add a reader of the bare-issue-number keying
that #370 must re-key, and would mis-stamp the card when a re-dispatch for the
same issue is already in flight. An empty `runId` is a handled case — the card
simply carries no trace back-reference.

**Four outcomes, four values.** `created` (a card is in front of the operator),
`updated` (an open card for the same condition absorbed the observation and its
payload moved), `refreshed` (an open card absorbed the observation and was
deliberately kept as it was), and `not_applicable` (the daemon evaluated the
producer's own precondition and it does not hold, e.g. a pr-merge punt that
turned out to be in-flight CI rather than branch protection). A failure is an
**error**, never an outcome.

`refreshed` is what a raise gets when replacing the open card would have
**stripped a remedy off it**. `budget-ceiling:<repo>#<n>` is one idempotency key
carrying two structurally different offers — with the `budget.raiseCeiling`
option when the spend was corroborated, without it when it was not — and
`Store.Raise`'s open-record branch replaced the whole payload, so a later
uncorroborated observation silently rewrote a working one-click fix into two
noops, including on a card the Go scheduler had raised. The store now keeps the
stronger record. The rule is one-directional: a raise carrying a remedy still
replaces (in-place escalation works), and a raise that ADDS one to a
remedy-free card still replaces.

`Store.Raise`'s `suppressed` is deliberately **not** part of this contract: it
is a standing-only branch, and no raiseable producer may be standing. The
handler treats it as a contract violation and errors, naming the value — which
is what a future standing producer added to the allowlist would hit on its first
raise.

**The `abandoned-dispatch` card is informational, and it has THREE bodies.**
`forceClearStuckSlots` has one call site — `abortAll`'s abort deadline — and
`abortAll` is reached only from Stop / Abort / `deactivate()`, so every card
this producer raises follows an operator's own Stop. It is `approve`/`fyi` with
two noop options and no Retry, because re-dispatching work the operator just
cancelled is not a remedy.

The funnel has two arms and two booking outcomes, and what is TRUE differs on
every fact an operator acts on, so the required `situation` param names which
one this is:

| `situation`                 | What happened                                                                                                 | What the body says                                                                                                     |
| --------------------------- | ------------------------------------------------------------------------------------------------------------- | ---------------------------------------------------------------------------------------------------------------------- |
| `reservation-never-started` | Wedged inside `startSlotInner`'s worktree setup; never became a slot                                          | No stage ran, nothing was written, no run state exists. No uncommitted work to rescue and nothing recorded to be stale |
| `slot-worktree-preserved`   | A real slot; the force-clear booked its terminal outcome                                                      | Nothing is blocked. The worktree is preserved and may hold uncommitted work; the Go-side state may be stale            |
| `claim-taken-then-wedged`   | The dispatch had claimed its own outcome, so the force-clear stood down — and then wedged before its callback | **Something is still held**: the Go scheduler's running-slot seat was never released, so the issue is not dispatchable |

`situation` selects **prose only** — key, kind, severity, options and expiry are
identical in all three, so a caller-supplied value can never change what a card
can DO. It is rejected when unrecognised rather than defaulted, because a
default prints a confident wrong body. It cannot be derived daemon-side: only
the calling frame knows which arm it is in and whether the dispatch's own
terminal callback had already claimed the outcome.

Four run-scoped producers remain Go-only, with reasons recorded in
`internal/orchestrator/testdata/terminal_behaviors.json`: `auth-preflight`,
`branch-fork`, `unverified-deliverable` and `unverified-deliverable-streak` —
the last two share a seam (the `gate verify` CLI raising directly, rather than
an IPC round-trip that would make the extension re-classify a finding Go
already classified) but are two producers, not one. `auth-preflight` has two
Go triggers sharing the key `auth-failure:{repo}#{issue}`: the identity
preflight, and the `CatPermission` escalation gate in the stage loop. The gate
covers the default single-identity path and both dispatch arms (#4).

**One declared coverage gap on the extension path:** of
`HeadlessOrchestrator`'s three pipeline-ceiling stops, only the BETWEEN-STAGE
one raises. The pre-stage hard stop ("refusing to start `<stage>`") and the
mid-stage hard stop terminate on the same ceiling and card nothing.

### Build Operations

Detects the project build system and runs the build. Consolidates build logic
from skill shell cascades into the deterministic Go layer. Used by
`skills/nightgauge-feature-dev/SKILL.md` Phase 4.1.5.

```bash
# Detect and run project build (go.mod → package.json "build" → skipped)
nightgauge build run

# JSON output (used by pipeline stages — matches build_verification schema in dev-{N}.json)
nightgauge build run --json

# Explicit working directory
nightgauge build run --workdir /path/to/project --json
```

**JSON output schema** (matches `build_verification` in `dev-{N}.json`):

```json
{
  "ran": true,
  "status": "passed",
  "commands": ["npm run build"],
  "output": "...",
  "timestamp": "2026-04-29T12:00:00Z"
}
```

`status` values: `"passed"` | `"failed"` | `"skipped"`

Stale SDK dist auto-healing is built in: if `npm run build` fails with a stale
SDK dist marker, the binary rebuilds the SDK and retries once before reporting
`"failed"`.

---

### Format Operations

Detects the project formatter and runs it at project scope (not per-file),
except on Dart projects (`pubspec.yaml`): there `dart fix --apply` and
`dart format` run only on the `.dart` files the branch changed against its base
(committed, staged, unstaged and untracked), minus any path matched by the root
`analysis_options.yaml` `analyzer.exclude`. With no such file the result is
`ran: false`, `formatter: "dart format"` and an explanatory `output`, and `dart`
is not invoked. An unresolvable base or malformed `analysis_options.yaml` is an
error, never a whole-tree run. Distinct from `internal/hooks/format.go` which operates per-file via post-save
hooks. Used by `skills/nightgauge-feature-dev/SKILL.md` Phase 6.3.

```bash
# Detect and run project formatter
# Detection order: npm format → .prettierrc* → dprint.json → go.mod → pubspec.yaml
nightgauge format run

# JSON output
nightgauge format run --json

# Explicit working directory
nightgauge format run --workdir /path/to/project

# Dart: diff against a named base (default: origin/HEAD, then main, then master)
nightgauge format run --base main
```

**JSON output schema**:

```json
{
  "ran": true,
  "formatter": "npm run format",
  "output": "...",
  "timestamp": "2026-04-29T12:00:00Z"
}
```

**Missing formatter**: on the npm path, the first command of `scripts.format`
must be in `node_modules/.bin` (of the workdir or an ancestor) or on `PATH`.
When it is not, `format run` exits 1 without invoking npm and names the command
and the remedy:

```text
format run: environment: formatter "prettier" is not installed (npm run format needs it in node_modules/.bin); run `npm ci` in <dir> and retry
```

A later command in the script that exits 127 gets the same prefix and remedy:
`a command in the npm run format script is not installed (exit 127)`. A
formatter that ran and failed reports `npm run format failed: <status>` and its
output.

---

### E2E Operations

Detects E2E test frameworks in the project and executes test suites.
Centralizes E2E detection logic from skill shell cascades into the deterministic
Go layer. Closes audit appendix row **B8**.

Detection order: Playwright > Cypress > Vitest > Jest > Go test.

Used by `skills/nightgauge-feature-validate/SKILL.md` Phase 1.2 and Phase 2.1.

#### `e2e detect`

Scans the project for E2E frameworks, config files, and test directories.
No commands are executed — pure file system detection.

```bash
# Detect E2E frameworks in the current directory
nightgauge e2e detect

# JSON output (used by pipeline stages)
nightgauge e2e detect --json

# Explicit working directory
nightgauge e2e detect --workdir /path/to/project --json
```

**JSON output schema**:

```json
{
  "detected": true,
  "frameworks": ["playwright", "cypress"],
  "config_files": ["/path/to/playwright.config.ts"],
  "test_dirs": ["e2e", "tests/e2e"],
  "timestamp": "2026-04-29T12:00:00Z"
}
```

`frameworks` values (in detection precedence order): `"playwright"` | `"cypress"` | `"vitest"` | `"jest"` | `"go"`

**Config file detection**:

| Framework  | Config files checked                                |
| ---------- | --------------------------------------------------- |
| Playwright | `playwright.config.ts`, `.js`, `.mts`, `.mjs`       |
| Cypress    | `cypress.config.ts`, `.js`, `.json`, `cypress.json` |
| Vitest     | `vitest.config.ts`, `.js`, `.mts`, `.mjs`           |
| Jest       | `jest.config.ts`, `.js`, `.json`, `.mjs`            |
| Go         | `go.mod` + at least one `*_test.go` file            |

**Test directory detection**: `e2e/`, `tests/e2e/`, `test/e2e/`

#### `e2e run`

Executes the E2E test suite using the detected (or specified) framework.

```bash
# Auto-detect framework and run
nightgauge e2e run

# JSON output
nightgauge e2e run --json

# Use explicit framework (skips detection)
nightgauge e2e run --framework playwright --json
nightgauge e2e run --framework cypress --json

# Explicit working directory
nightgauge e2e run --workdir /path/to/project --json
```

**`--framework` values**: `playwright` | `cypress` | `vitest` | `jest` | `go`

When `--framework` is omitted, the first framework returned by `e2e detect` is
used.

**JSON output schema**:

```json
{
  "ran": true,
  "status": "passed",
  "framework": "playwright",
  "commands": ["npx playwright test"],
  "output": "...",
  "timestamp": "2026-04-29T12:00:00Z"
}
```

`status` values: `"passed"` | `"failed"` | `"skipped"`

**Exit codes**:

| Code | Meaning                                           |
| ---- | ------------------------------------------------- |
| 0    | Tests passed (or skipped — no framework detected) |
| 1    | Tests failed or command error                     |

**Framework commands**:

| Framework  | Command executed         |
| ---------- | ------------------------ |
| Playwright | `npx playwright test`    |
| Cypress    | `npx cypress run`        |
| Vitest     | `npx vitest run --run`   |
| Jest       | `npx jest e2e`           |
| Go         | `go test -run E2E ./...` |

---

### Integration Operations

#### `integration probe-platform`

Probes platform API endpoints from an embedded YAML manifest and emits a
deterministic 6-category JSON report (WORKING, AUTH_REQUIRED, AUTH_MISMATCH,
NOT_FOUND, BROKEN, STUB). Implements audit appendix row B32 — absorbs the
curl-loop previously inlined in
`skills/nightgauge-integration-audit/SKILL.md` Phase 2.

Categorization is purely status-code + body-shape based. No LLM, no schema
inference. The default manifest mirrors the endpoint list in the
integration-audit skill; the canonical, human-visible copy lives at
`configs/integration-platform-endpoints.yaml` (refresh manually when platform
routes change).

**Usage:**

```bash
nightgauge integration probe-platform [flags]
```

**Flags:**

| Flag          | Default                 | Description                             |
| ------------- | ----------------------- | --------------------------------------- |
| `--base-url`  | `http://localhost:3000` | Platform API base URL                   |
| `--auth-mode` | `none`                  | Auth mode: `jwt`, `license`, or `none`  |
| `--token`     | empty                   | Auth token sent per `--auth-mode`       |
| `--manifest`  | embedded                | Path to a custom endpoint manifest YAML |
| `--timeout`   | `5s`                    | HTTP timeout per request                |
| `--json`      | `false`                 | Output results as JSON                  |

**Exit codes:**

| Code | Meaning                                                           |
| ---- | ----------------------------------------------------------------- |
| `0`  | All results are `WORKING` or `STUB` (no real findings)            |
| `1`  | At least one `AUTH_REQUIRED`/`AUTH_MISMATCH`/`NOT_FOUND`/`BROKEN` |
| `2`  | Config or IO error (manifest load failure, etc.)                  |
| `3`  | Server unreachable (every probe transport-errored)                |

**Categorization rules:**

| HTTP status                  | Body shape                              | Category                       |
| ---------------------------- | --------------------------------------- | ------------------------------ |
| 2xx                          | non-empty, non-stub                     | `WORKING`                      |
| 2xx                          | empty / `[]` / `{}` / `null` / length<4 | `STUB`                         |
| 401                          | any                                     | `AUTH_REQUIRED`                |
| 403                          | any                                     | `AUTH_MISMATCH`                |
| 404                          | any                                     | `NOT_FOUND`                    |
| 5xx                          | any                                     | `BROKEN`                       |
| other (3xx, transport error) | any                                     | `BROKEN` (with `error` detail) |

**JSON output schema (`ProbeReport`):**

```json
{
  "v": 1,
  "base_url": "http://localhost:3000",
  "auth_mode": "jwt",
  "categories": {
    "WORKING": 32,
    "STUB": 2,
    "AUTH_REQUIRED": 1,
    "AUTH_MISMATCH": 0,
    "NOT_FOUND": 4,
    "BROKEN": 1
  },
  "results": [
    {
      "group": "AUTH",
      "method": "GET",
      "path": "/v1/auth/me",
      "resolved_path": "/v1/auth/me",
      "status_code": 200,
      "category": "WORKING",
      "body_preview": "{\"id\":\"...\"}",
      "duration_ms": 14
    }
  ],
  "unreachable": false,
  "generated_at": "2026-05-03T13:55:30Z"
}
```

**Path placeholder substitution:** segments matching `:identifier` (e.g.
`:id`, `:teamId`) are replaced with the literal `probe` before the request is
issued. The verb categorizes route existence, not response content; sentinel
substitution lets `:id`-shaped paths receive a real HTTP response.

**Manifest format:**

```yaml
version: 1
groups:
  AUTH:
    - { method: GET, path: /v1/auth/me }
    - { method: POST, path: /v1/auth/web/github }
  WEBHOOKS:
    - { method: POST, path: /v1/webhooks/github, auth_mode: none } # per-entry override
```

`auth_mode` on an entry overrides the global `--auth-mode` for that endpoint
only. The platform API answers only credentialed requests, so `none` is
reserved for webhook receivers, which authenticate by signature; a test fails
any other entry that sets it (#4115).

**Examples:**

```bash
# Probe localhost with no auth, human output
nightgauge integration probe-platform

# Authenticated probe, JSON output
nightgauge integration probe-platform \
  --base-url https://api.nightgauge.dev \
  --auth-mode jwt --token "$TOKEN" --json

# Custom manifest
nightgauge integration probe-platform \
  --manifest configs/integration-platform-endpoints.yaml --json
```

---

### CI Operations

CI check operations including PR status polling, log retrieval,
workflow command discovery, and diff classification for CI fast-track.

```bash
# Poll CI check status for a PR
nightgauge ci wait <pr-number>
nightgauge ci wait 42 --timeout 60 --poll 15
nightgauge ci wait 42 --required-only

# Fetch CI logs
nightgauge ci logs <pr-number>

# Parse CI workflow and discover run-step commands
# Auto-discovers .github/workflows/ci.yml or ci.yaml
nightgauge ci discover-commands
nightgauge ci discover-commands --workflow .github/workflows/ci.yml --json

# Classify a diff into a CI fast-track decision
nightgauge ci classify --base <ref> --head <ref> [--json]
nightgauge ci classify --base origin/main --head HEAD --json
```

#### `ci classify`

Classifies the diff between `--base` and `--head` into a CI fast-track decision
(#4127). The always-running `changes` gate job consumes this to skip the heavy
`build-and-test` steps on documentation-only changes — only the expensive
**steps** are gated, never the required **job** itself, so branch protection
never deadlocks on a skipped required status check.

```bash
# Compare a PR head against its target branch (machine-readable)
nightgauge ci classify --base origin/main --head HEAD --json

# Compare two explicit SHAs
nightgauge ci classify --base "$BASE_SHA" --head "$HEAD_SHA" --json
```

**Flags:**

- `--base REF` — base ref/SHA (**required**)
- `--head REF` — head ref/SHA (default: `HEAD`)
- `--json` — output JSON (default: human-readable line)
- `--workdir PATH` — project root (default: current working directory)

**JSON output schema:**

```json
{
  "change_class": "docs_only",
  "run_heavy": false,
  "pr_heavy": false,
  "workflow_tests": false,
  "jobs": {
    "run_build": false,
    "run_go_tests": false,
    "run_e2e": false,
    "run_vsix_audit": false
  },
  "reason": "change_class=docs_only is fast-trackable — heavy CI jobs skipped"
}
```

`change_class` is one of `docs_only` | `config_only` | `source` | `mixed` |
`empty` (plus `unknown` on fail-open). `run_heavy` is `false` only for
`docs_only` / `empty`; every other class (including `config_only`) runs the full
suite. **Fail-open:** an unclassifiable diff (e.g. a failed `git diff`) returns
`change_class=unknown` with `run_heavy=true`, so CI never under-tests a change it
could not classify. `pr_heavy` is true when the diff touches a
`PRHeavyPaths` script; `workflow_tests` is true when it touches
`.github/workflows/`, selecting `WorkflowReadingTestPackages` on the light path.
Fail-open sets both true.

See [GATE_RELAXATION.md § "CI fast-track"](GATE_RELAXATION.md#2-ci-fast-track-4127)
for the fast-track surface and the `ci_jobs` → workflow-gate mapping.

**`ci discover-commands` JSON output schema**:

```json
{
  "commands": ["npm run format:check", "npm run lint", "npm run build"],
  "checks": [
    { "command": "npm run format:check", "workflow": "lint.yml", "step": "Prettier (format check)" }
  ],
  "workflow_path": ".github/workflows/lint.yml",
  "workflow_paths": [".github/workflows/lint.yml", ".github/workflows/ci.yml"],
  "framework": "node",
  "timestamp": "2026-04-29T12:00:00Z"
}
```

`framework` values: `"node"` | `"go"` | `"flutter"` | `"unknown"`

With no `--workflow`, every workflow under `.github/workflows/` that runs on
`pull_request` or `merge_group` is scanned. A `run:` block with runner setup
(`sudo`, `apt-get`, `$GITHUB_ENV`/`OUTPUT`/`STEP_SUMMARY`, `playwright install`,
`go install`, `pip install`, `git config --global`, `${{ }}`, `xvfb-run`,
`git fetch`/`git push`) is dropped whole, as is a step whose own `env:` binds a
`${{ }}` expression or whose `run:` reads a workflow- or job-level variable bound
to one (locally that input is empty);
a multi-line block is returned whole as one command.

Falls back to standard commands (`format:check`, `lint`, `typecheck`, `build`,
`test` from `package.json` scripts) when no workflow is found.

`ci discover-commands` is used by `skills/nightgauge-feature-validate/SKILL.md`
Phase 2.5.1.

#### `review prepare`, `review run` and `review record`

The deterministic half of feature-validate's independent review (#2839). See
[PR_REVIEW_PASSES.md](PR_REVIEW_PASSES.md).

```bash
nightgauge review prepare --issue N --json
nightgauge review run --issue N
nightgauge review record --issue N --tree T --findings F --started-at S
```

`prepare` returns `disabled`, a stored verdict (`reusable`, whose row it restores
for a fresh worktree), `cap_reached` (with the last catch's findings in `result`
and a ledger record naming the worktree, #2865), or a bundle by path. The bundle is
`.nightgauge/review/<N>-*`: inside the workspace, so every adapter reaches it with
no grant, and ignored, so it does not move the tree. `prepare` exits non-zero
where git does not confirm that, and removes the issue's earlier bundles. The
review's rules are the binary's embedded `internal/review/passes.md`, written into
the bundle. `run` spawns one headless reviewer through the stage's adapter with
`Read,Glob,Grep,Write`, and logs to `review-<N>-<unix>.log` in the clone's logs
directory, where it outlives the bundle. On `opencode` the reviewer gets a per-run
root of its own, deleted when it ends, and is refused with the reason in the
`catch` when it has no `provider/model` or its root cannot be prepared (#4537). `record`
validates the findings and prints `{verdict, summary, counts, fix, discovered}`.
Each finished round replaces the records of `producer:independent-review` in the
capture with its own `discovered`, so only the last finished round is filed.
Each record carries the checkout's run id. A plan-compliance claim that begins
`Criterion N:` also carries the text of the issue's criterion N (`criterion`,
#3186), N indexing the criteria of `ac-reconcile-{N}.json` when that report
exists, else `issue-{N}.json` `requirements.acceptance_criteria` (#3354); an out-of-range N or an unreadable issue context sets none. The findings
schema is unchanged: the link is derived from the claim.
Findings for a tree that moved, a missing or rejected file and a failed spawn all
record `catch` with no ledger event, so the next attempt reviews again. Outcomes
live in `gate-runs.jsonl` as kind `review`, which the local-gate answers ignore.

Every reviewer process of `review run` and `review quality` adds one row to
`review-usage.jsonl` in the pipeline state directory when it ends, whatever its
outcome: the run, the stage, the reviewer, its model, tokens and cost. The cost
is the CLI's own figure (`native`), else the rate card's (`computed`), else a
placeholder `0` (`unknown`). The run's history record copies its rows to
`reviews`. A reviewer leaves no row when `nightgauge review` itself is killed.

#### `ci gate-status`, `ci gate-run`, `ci gate-record` and `ci gate-count`

One tree-keyed ledger, `gate-runs.jsonl` in the pipeline state directory, counts
full gates and reuses a pass (#2784). `scripts/ci-local.sh` and feature-validate
Phase 2.5 go through these verbs; nothing writes the file by path.

```bash
nightgauge ci gate-status --kind local-gate --json
nightgauge ci gate-run
nightgauge ci gate-run --fast
RUN=$(nightgauge ci gate-record --event start --kind parity --tree "$TREE" --full)
nightgauge ci gate-record --event finish --run-id "$RUN" --kind parity --tree "$TREE" \
  --verdict pass --full --seconds 120
nightgauge ci gate-record --event finish --run-id "$RUN" --tree "$TREE" --verdict fail \
  --full --seconds 900 --failed-step "publication boundary"
nightgauge ci gate-count --json
```

`gate-record --event finish` takes repeatable `--failed-step` (an assertion
failed) and `--infra-step` (the check could not run), stored on the ledger line
as `failed_steps` and `infra_steps` in declared order (#2847). Other events
refuse them. `ci-local.sh` passes them when the binary's help lists them, so an
older binary still records the verdict.

`gate-run --fast` runs the default gate's fast static subset, `bash
scripts/ci-local.sh --fast`: the steps marked `--fast` on their own `run_step`
or `run_group` call (`--list-steps --fast` lists them). The subset typechecks
each TypeScript workspace package the change touches, unless the package
depends on another workspace package, whose types are build output. It is not a gate: no
worktree guard, no ledger event, never reused, and it exits with the script's
code. A declared `local_gate` has no fast subset, so it says so and exits 0.

`gate-status` prints `reusable`, `reason`, `tree`, `gate_command`,
`gate_records_itself`, and `passed_stage`, `passed_at` and `passed_seconds` when
reusable, and `gate_error` when a declared gate fails validation. `gate_command`
renders the repository's `local_gate`, else `bash scripts/ci-local.sh` when that
script exists. It is for display and is never executed: arguments may hold shell
metacharacters. `gate-run` runs each step as an argv, stops at the first failure,
and fails on a `gate_error` or a repository with no gate.

`gate-run` allows one gate per worktree (#3207). A guard file in the pipeline
state directory, keyed on the worktree, names the running gate. A second
`gate-run` on the same tree waits for it and exits with its result. One on a
different tree supersedes it: the running gate's process group gets SIGTERM, then
SIGKILL after 10 s, and is verified dead before the ledger records that run as
`superseded` and the new gate starts. Gates in other worktrees are untouched.
The guard records the holder's pid with its process start time and host, and
the start time of the running step's group leader. A guard is stale, and
reclaimed, when the pid is dead, its start time differs (a reused pid, or a
guard that survived a reboot), or the guard is older than the gate timeout
`hooks.pre_push.timeout_seconds` (default 1800 s); on another host only the age
is judged. A stale holder's step group is stopped only while its leader's start
time still matches, so a reused pgid is never signalled. A same-tree wait is
bounded by the same timeout and exits `75` naming the guard file. SIGINT,
SIGTERM and SIGHUP to `gate-run` are forwarded to the running step's group,
which gets SIGKILL after 10 s (at once on a second signal) and is verified dead;
no further step starts, the ledger records `infra`, the guard is released, and
`gate-run` exits `128+signo`. Exit `75` means the holder could not be stopped or
the wait timed out, so nothing ran. Exit `76` means this gate was superseded,
which is not a failure. `gate-run` exports `NIGHTGAUGE_GATE_RUN_ID` to the gate, and
`ci-local.sh` and `gate-record --event start` record under it. It records a
declared `local_gate` itself, as kind `parity`.

`gate-count` prints how many full gates one issue's pipeline run ran:
`issue`, `pipeline_run`, `full`, `passed`, `failed`, `infra`, `superseded`,
`unfinished`, `reused` and `seconds`. Events carry the run from
`NIGHTGAUGE_RUN_ID`; `--issue` and `--run` override the stage's environment, and
an empty `--run` counts every run of the issue. A run id with several finishes
counts once, and `superseded` wins over the `infra` a stopped gate's own trap
may record.

A pass is reusable only when it was full, the tree held still for the whole run,
and no later failure or infrastructure stop landed on that tree. A `local-gate`
pass satisfies both kinds. A `parity` pass satisfies only `parity`, because the
discovered commands omit the repository's full test suite. Anything the ledger
cannot prove means run the gate. Issue and stage come from
`NIGHTGAUGE_ISSUE_NUMBER` and `NIGHTGAUGE_STAGE`, falling back to the branch for
the issue.

---

### Logs Operations

Deterministic readers over local pipeline session logs in the clone's logs
directory (`nightgauge layout path logs`). Distinct from `nightgauge ci logs <run-id>`,
which downloads CI workflow run logs from GitHub.

Two writers produce these logs: the extension's `LogFileWriter`, and
`nightgauge run` for a run started from a terminal (#1903, `internal/sessionlog`).
Both write `YYYY-MM-DD_<issue>_session.log` (UTC day) with one
`[ISO-8601] [LEVEL] [tag] message` record per line, so the readers here, log
retention and the extension's Output window read either one. A CLI run's log
holds its stage and phase lines and the scheduler's `#N:` log lines, filed
under the checkout the run executes in, and only for issues that process is
running.

- **Tags:** the writer always fills the tag: the stage, `pipeline` before the
  first stage, or `session` for its own records. A run's output only fills
  the message, so it cannot forge one of them.
- **Session records:** each run opens with `run <run-id> started` and closes
  with `run <run-id> finished`, using the run id the scheduler assigned. A
  `session` warning reports records that could not be written, once writing
  works again.
- **Continuations:** a log entry's further lines are continuations (`| `) in
  the same log.
- **Long lines:** a message over 16 KiB is cut with a `[truncated: …]` marker.
- **Redaction:** before anything is written, terminal escapes and control
  characters are removed and the text passes the core's credential redactor
  (`credshape`), which also finds a credential or key block split across
  writes.
- **File handling:** the file is opened append-only without following a
  symlink, is refused unless it is a regular file, and is kept at mode 0600.
  A retried dispatch adds to it rather than overwriting it, and a run killed
  mid-stage leaves every complete line parseable.

#### `logs scan-failures`

Scans `*_session.log` in the clone's logs directory with the canonical 16-pattern
regex set and emits matched lines per file. Replaces ~80 lines of inline
Python in `skills/nightgauge-retro/SKILL.md` Phase 2.3 (audit row B29).

```bash
# Default: scan current working directory
nightgauge logs scan-failures --json

# Explicit workdir + filters
nightgauge logs scan-failures --workdir /path/to/repo --json
nightgauge logs scan-failures --since 2026-04-01 --json
nightgauge logs scan-failures --issue 3087 --json
```

**Flags:**

- `--workdir PATH` — project root (default: current working directory)
- `--issue N` — filter to logs whose filename contains this issue number
  (`YYYY-MM-DD_NNN_session.log`); `0` = all
- `--since YYYY-MM-DD` — lower bound for the date prefix in the log filename
- `--json` — output JSON (default: human-readable)

**Exit codes:** `0` scan completed (zero matches is not an error); `2` hard
error.

**Filename pattern**: `YYYY-MM-DD[_NNN]_session.log`. The optional `NNN`
issue prefix is parsed when present; logs without it have `issue_number: null`.

Each line is bounded to 300 bytes; per-file matches capped at 50 (mirrors the
existing Python parser's behavior).

**JSON output schema** (stable v1):

```json
{
  "v": 1,
  "filters": {
    "issue": 0,
    "since": "2026-04-01",
    "workdir": "/path/to/repo"
  },
  "log_files_scanned": 12,
  "files_with_signals": 3,
  "log_signals": [
    {
      "log_file": "2026-04-22_3087_session.log",
      "issue_number": 3087,
      "date": "2026-04-22",
      "failure_signals": [
        { "line": 42, "text": "[ERROR] tests failed: 3 failures" },
        { "line": 88, "text": "build failed with rc=2" }
      ]
    }
  ],
  "warnings": [],
  "oldest_log_date": "2026-04-02"
}
```

`oldest_log_date` is the date of the earliest log scanned. Log retention deletes
whole session logs, so a `--since` range that reaches back past it is absent:
reported with no error and no warning.

The 16-pattern set is the source of truth in
`internal/cmd/scanfailures/scanner.go` (`var FailurePatterns`). Failure
_classification_ (bucketing into one of 7 categories) is owned separately by
`nightgauge failure classify` (audit row B44) and lives in
`scripts/retro/classifiers/failure_classifier.py`.

Used by `skills/nightgauge-retro/SKILL.md` Phase 2.3.

#### `logs prune`

Applies log retention now (ADR-024 § 11). Each log directory (the clone's
logs directory, `nightgauge layout path logs`, and the machine state `logs/`) is
held to a total size cap and a maximum file age, set by machine-tier
`pipeline.logs.max_size_mb` (default 200) and `pipeline.logs.max_age_days` (default 30). Files older than
the age cap go first, then the oldest files until the directory is under the
size cap.

Never deleted: the live file `go-backend.log` (which lives in the checkout's
directory, `nightgauge layout path checkout go-backend.log`) and the current UTC day's ledger
segment `github-api-YYYY-MM-DD.jsonl` (earlier segments, size backups and a
pre-segment `github-api.jsonl` are prunable),
files written in the last hour, files of a run that is not terminal (running,
queued, paused or parked; every issue-keyed file when the run state cannot be
read), dot files, symlinks, subdirectories, and anything outside the resolved
directory. A log directory that is itself a symlink is refused. When only such
files remain over the cap, pruning stops and `nightgauge doctor` reports the
directory (`NGD043`).

The same prune runs at `nightgauge serve` start and daily while it runs, and at
CLI start when the last prune (the mtime of `logs/.last-prune`) is over a day
old.

```bash
nightgauge logs prune --dry-run
nightgauge logs prune --workdir /path/to/repo --json
```

---

### Release Operations

Deterministic verbs for monitoring upstream GitHub releases. Replaces the
inline `gh api` + Python embedded in
`skills/nightgauge-release-watch/SKILL.md` Phases 2–4 (audit row B33).
Output schemas are stable v1 — additive evolution only.

#### `release fetch`

Fetches releases from `GET https://api.github.com/repos/{source}/releases`,
optionally filters to releases strictly newer than `--since` (semver), and
emits a stable v1 JSON document.

**Usage:**

```bash
nightgauge release fetch --source <owner/repo> [flags]
```

**Flags:**

| Flag        | Default           | Description                                               |
| ----------- | ----------------- | --------------------------------------------------------- |
| `--source`  | (required)        | GitHub repo slug to query, e.g. `anthropics/claude-code`  |
| `--since`   | empty (no filter) | Lower-bound semver; only strictly-newer releases are kept |
| `--limit`   | `10`              | Maximum releases to fetch (sent as `per_page`)            |
| `--workdir` | current directory | Reserved for parity with sibling verbs; currently unused  |
| `--json`    | `false`           | Output result as JSON                                     |

**Exit codes:**

| Code | Meaning                                                                |
| ---- | ---------------------------------------------------------------------- |
| `0`  | Fetch completed (zero releases is not an error)                        |
| `2`  | Hard error (bad flag, transport failure, non-2xx status, decode error) |

**Authentication:** the verb sends `Authorization: Bearer <token>` when one is
available — order: `GITHUB_TOKEN` → `GH_TOKEN` env var (there is no `--token`
flag; a token on argv is visible through `ps`). An absent
token still works for public repos but at the lower 60/hr rate limit.

**JSON output schema (`FetchResult`):**

```json
{
  "v": 1,
  "source": "anthropics/claude-code",
  "since": "2.1.74",
  "limit": 10,
  "fetched_at": "2026-05-03T14:55:30Z",
  "filtered": 2,
  "releases": [
    {
      "tag_name": "v2.1.75",
      "name": "2.1.75",
      "published_at": "2026-04-22T10:00:00Z",
      "body": "## What's changed\n\n- Added foo …",
      "html_url": "https://github.com/anthropics/claude-code/releases/tag/v2.1.75",
      "prerelease": false,
      "draft": false
    }
  ]
}
```

**Examples:**

```bash
# All releases (last 10), no filter
nightgauge release fetch --source anthropics/claude-code --json

# Only releases newer than 2.1.74
nightgauge release fetch --source anthropics/claude-code --since 2.1.74 --json

# Smaller window
nightgauge release fetch --source anthropics/claude-code --limit 5
```

#### `release classify-changes`

Reads a JSON document (a `FetchResult` or a bare `[]Release` for piping
convenience) from `--input` or stdin, walks each release body line-by-line,
and emits one `ClassifiedChange` per `-`-prefixed bullet using the canonical
five-bucket prefix mapping.

**Usage:**

```bash
nightgauge release classify-changes [flags]
```

**Flags:**

| Flag        | Default | Description                                              |
| ----------- | ------- | -------------------------------------------------------- |
| `--input`   | empty   | Path to JSON input; empty = stdin                        |
| `--workdir` | empty   | Reserved for parity with sibling verbs; currently unused |
| `--json`    | `false` | Output result as JSON                                    |

**Exit codes:**

| Code | Meaning                    |
| ---- | -------------------------- |
| `0`  | Classification completed   |
| `2`  | Input read or decode error |

**Classification rules:**

| Body-line prefix (case-insensitive)  | `type`        |
| ------------------------------------ | ------------- |
| `Added …`                            | `feature`     |
| `Fixed …`                            | `fix`         |
| `Breaking …`                         | `breaking`    |
| `Deprecated …`                       | `deprecation` |
| `Improved …` / `Changed …` / default | `improvement` |

`[BRACKETED]` annotations on each line are extracted into `changes[].tags`
in order of appearance. Backticks are stripped from `description`. Lines
that do not start with `-` are ignored, and releases that produce zero
classified changes are dropped (mirrors the `if changes:` guard in the
pre-migration Python).

**JSON output schema:** a top-level array of `ClassifiedRelease` values.
The shape is pinned byte-for-byte to the pre-migration
`/tmp/release-watch-classified.json` so the release-watch skill's Phase 5+
scoring code consumes the new output without changes.

```json
[
  {
    "version": "2.1.75",
    "published_at": "2026-04-22T10:00:00Z",
    "changes": [
      { "type": "feature", "description": "Added foo", "tags": ["VSCode", "SDK"] },
      { "type": "fix", "description": "Fixed bar", "tags": [] }
    ]
  }
]
```

**Examples:**

```bash
# Pipe directly from fetch
nightgauge release fetch --source anthropics/claude-code --json | \
  nightgauge release classify-changes --json

# Re-classify a previously fetched document
nightgauge release classify-changes --input /tmp/release-watch-new.json --json
```

Used by `skills/nightgauge-release-watch/SKILL.md` Phases 3–4.

#### `release notify-findings`

Routes the high-impact `issues_created` findings from a release-watch
creation-log to a Discord **alert sink** (#4058), surfacing new-model /
breaking-change findings beyond the VSCode Discovery tab.

```bash
nightgauge release notify-findings --creation-log <path> [flags]
```

| Flag             | Default                         | Purpose                                                                                   |
| ---------------- | ------------------------------- | ----------------------------------------------------------------------------------------- |
| `--creation-log` | _(required)_                    | Path to a `creation-log-<provider>.json`                                                  |
| `--webhook-env`  | `RELEASE_WATCH_DISCORD_WEBHOOK` | Env var holding the Discord webhook URL; **unset/empty disables the sink**                |
| `--min-score`    | `70`                            | Route only findings with `score >= this` (mirrors `autonomous_discovery.score_threshold`) |
| `--max`          | `3`                             | Cap on findings routed (mirrors the per-release cap)                                      |
| `--dry-run`      | `false`                         | Build the payload and report, but do not POST                                             |
| `--json`         | `false`                         | Emit the `NotifyResult` as JSON                                                           |

**OPT-IN + BEST-EFFORT:** with no webhook env set the command is a clean no-op,
and a webhook delivery failure is reported (exit 0) rather than failing — an
alerting hiccup never breaks the release-watch run. Posts one consolidated
embed per provider-release; the embed timestamp is taken from the log's
`run_started_at` (deterministic).

**Exit codes:** `0` finished (sent / skipped / best-effort delivery failure) ·
`2` hard error (missing/unreadable/unparseable creation-log).

```bash
# Route the claude-code provider's findings (reads the webhook from the env var)
export RELEASE_WATCH_DISCORD_WEBHOOK="https://discord.com/api/webhooks/<id>/<token>"
nightgauge release notify-findings \
  --creation-log "$(nightgauge layout path checkout release-watch/creation-log-claude-code.json)" --json
```

Invoked by the `release-watchdog.yml` workflow after each provider's discovery
run; the webhook URL comes from the `RELEASE_WATCH_DISCORD_WEBHOOK` repository
secret.

---

### Model Watch Operations

Deterministic intake for vendor **model** releases, behind
`skills/nightgauge-model-watch/SKILL.md` (#83). Output schemas are stable v1;
additive evolution only.

#### `model-watch classify`

Reads an input directory: a `manifest.json` (`provider`, `tiers`, optional
`model_id` and `display_name`, `sources[]{file,url,kind}`) plus the fetched page
text it names. It compares the release against the baseline registry and emits
`{v, provider, model_id, patch, overlays[], defects[], capabilities[], dropped[]}`.

```bash
nightgauge model-watch classify --input <dir> [flags]
```

| Flag         | Description                                                           |
| ------------ | --------------------------------------------------------------------- |
| `--input`    | Directory holding `manifest.json` and the page text (required)        |
| `--registry` | Baseline registry snapshot (`{"models": [...]}`); default is embedded |
| `--overlays` | Overlay directory used to choose `create` or `edit` proposals         |
| `--json`     | Emit JSON for the skill                                               |

- `patch.add` is the proposed descriptor. It holds typed values only. `patch.demote` deprecates each
  non-deprecated holder of the same (provider, band). A model already in the
  baseline, or none named, yields an empty patch and no findings.
- `capabilities[]` lists `effort_level` entries the band's prior holder lacked
  and `unextracted` facts no rule found.
- `defects[]` reports a thinking-disable ceiling below the top supported effort
  as `thinking_effort_400`. `overlays[]` holds one proposal per documented
  propensity axis. Each carries an `issue` (`title`, `body`, `labels`); labels
  are only `type:bug` or `type:feature`.
- Every quote is truncated to 240 runes, stripped of backticks and screened for
  prompt injection in block mode, whatever `sanitization.mode` says. A
  screened-out finding appears in `dropped[]`.

The verb has no `--apply` and never writes the registry. Exit `0` on success,
including an empty result; exit `2` on a bad input dir, manifest, source file or
registry snapshot.

---

### Follow-up Filing Operations

Post-merge filers governed by
[SELF_IMPROVEMENT_BOUNDARIES.md Rule 5](SELF_IMPROVEMENT_BOUNDARIES.md#rule-5-autonomous-issue-filing-is-governed)
and the [`follow_up_filing`](CONFIGURATION.md#follow-up-filing) gate (#480).
Both `followup materialize` and `spike materialize` resolve the gate from
`.nightgauge/config.yaml` and fail closed to report-only.

#### `followup materialize`

Files the run's `discovered-work-<N>.json` records (ADR 027) as issues. Behind
`skills/nightgauge-followup-materialize/SKILL.md`, which the scheduler runs after
pr-merge on every issue whose capture holds records. The same sequence runs
in-process when a run ends without success (#3685), so a manual run is needed
only for records an error or the per-run cap left behind.

```bash
nightgauge followup materialize <issue-number> [flags]
```

| Flag        | Description                                                                    |
| ----------- | ------------------------------------------------------------------------------ |
| `--repo`    | Repository (default: config). Never taken from a record                        |
| `--project` | Project board number (default: config)                                         |
| `--workdir` | Directory holding `.nightgauge/config.yaml` (default: cwd)                     |
| `--run-dir` | Directory holding the capture (default: the pipeline state dir)                |
| `--dry-run` | Report the would-file list; reads only the parent's body, keeps the capture    |
| `--json`    | Emit `{issue, gate, report_only, reason, items[], refused}`; per-item `status` |

Per record: an issue other than the parent, open or closed, whose body already
carries the `<!-- discovered-work: id=… issue=#N -->` marker is
`already-exists` (detail `marker on closed #M` for a closed one). A marker in
the parent #N's own body is `tracked-by-parent` (below). An
open issue filed from discovered work (it carries the marker) in the last 14
days, by a trusted author, whose title is at least 0.7 similar (token Jaccard;
issue references, backticks and punctuation ignored) and whose first candidate
file is the record's (or neither names one), gets a provenance comment
(`deduped`). A record duplicating another record of the same batch by that
rule is `deduped` onto the issue the other one files (detail
`duplicates <id> in this batch`), or `refused` with it when the cap refused it.
Otherwise an open issue by a trusted author whose normalized title equals the
record's, with or without the marker and of any age, also gets a provenance
comment (`deduped`, #3711).
An open issue in the same subsystem gets the record appended as a new
`## Part <letter>` section with the marker, the `Discovered in #N` back-link and
its own criteria: `Resolved: <summary>` and one `No longer true: <evidence>` per
evidence line (`folded`, detail `appended as Part X of #M`, not counted by the
cap, #3278). A record duplicating, by the same rule, an earlier record of the batch
that folded into (or already sits on) that issue adds no part: it is `deduped`
onto the issue with a provenance comment (detail `duplicates <id> in this
batch`, #3713). Otherwise the issue is created with `type:<t>`, Priority, Size,
Status=Backlog and `Discovered in #N (run R, stage S)` (`filed`). Report mode,
the kill switch or an untrusted issue author make every record `would-file`
with no forge write, unless it is `tracked-by-parent` or `duplicate`. The
parent's body is still read, best effort, so `tracked-by-parent` below holds
there too; marker and title lookups do not run. When no GitHub client can be
built, the command prints `followup materialize: parent body unavailable: <error>`
on stderr, reports without the read, and exits 0.

A subsystem candidate qualifies only on one of (#2872):

- its body names one of the record's candidate files as a path token (bounded
  by whitespace, a backtick, brackets or punctuation, so `b/a/x.go` does not
  name `a/x.go`), never a ubiquitous file such as `package-lock.json`, `go.mod`
  or `CHANGELOG.md`;
- it is an open sibling under the parent's own epic;
- it shares a `program:*` label with the parent;
- it shares two or more `component:*` labels with the parent that are not
  broad. A label carried by more than 15% of open issues is broad, as is every
  label when the count cannot be read. One shared label never qualifies.

Among qualifying candidates the parent is used only when nothing else
qualifies; then an epic sibling wins, then board Status Ready over Backlog, then
the stronger signal (file, program, labels), and the lowest number decides only
among equals. Epics, human-only issues, issues In progress, In review or Done,
and issues whose board item is archived are never folded into, and a record more
urgent than the pick's board Priority is filed on its own. A pick whose author fails the trust gate (a
trusted author, a bot in `autonomous.trusted_bots`, or a writer's approval; a
failed lookup counts as untrusted) is never folded into: the next qualifying
candidate is picked, or the record is filed on its own (#2872).

Before that, in either mode, a record is not filed when another record or the
parent already tracks it (#3186, #2872):

- `tracked-by-parent`: from any producer, its marker is already in the parent
  issue's current body, whatever the criterion under it says (detail
  `marker in #N's body`), or its summary or `criterion` restates a
  criterion this run's `pr-<N>.json` lists with status `unmet` (its run id equal
  to that file's `run_id`, absent equals absent; detail `criterion unmet on #N;
the PR says Refs`), or an unchecked `- [ ]` criterion in the parent issue's
  current body (detail `restates an unchecked criterion of #N`). For the PR's
  unmet list, texts restate each other when equal case-folded with whitespace
  collapsed, or when one contains the other and the shorter is at least 24
  characters. A parent-body criterion is live, editable text, so it matches
  more strictly: after dropping a leading `Resolved:` (the prefix of a folded
  part's criterion), backticks and trailing punctuation, the texts must be
  equal, or the shorter must be at least 24 characters and cover at least two
  thirds of the longer. A short, generic line contained in a longer, specific
  summary does not suppress the record. One `followup materialize` run reads
  each issue and board placement once and reuses it across records; only an
  append reads its issue again, so the edit never starts from a stale body.
  Near-duplicates of the records appended to one issue (#4468), or filed as one
  new issue (#4475), share a single read of its comments.
- `duplicate` (detail `duplicates <id>`): a `producer:independent-review` record
  whose issue and run id match a valid record from another source stage, which
  shares a candidate file, and shares at least one
  code identifier in the summaries and evidence: a backticked span, a `path:line`
  token, or a letter-led token with an internal `_` or `.` (`max_tested`,
  `opencode.json`). The shared files' paths, and identifiers inside them, do not
  count; `e.g.`, `i.e.`, bare numbers and ordinals never qualify.

A record that restates neither files as before. Filed, folded, deduped,
existing, reported, tracked and duplicate records are removed from the capture;
refused, invalid and undecided ones stay.

All the parts one run adds to an issue are written in one body edit (#4314). If
that edit fails, every record in it stays undecided and in the capture, the
error names them all, and the run stops before it creates any issue (exit `1`). A record that
would push the body past GitHub's 65,536-character limit is left out of the edit
and filed like an unmatched one, so it counts against the per-run cap.

Exit `0` on success, including a silent no-op when the capture is absent or
empty; exit `3` when the per-run cap refused records (`refused: K of T`);
exit `1` on an error. `spike materialize` uses the same gate and exit `3`.

---

### Hook Subcommands

Used by Claude Code hook entry points (thin shell wrappers):

```bash
nightgauge hook pre-tool-use        # PreToolUse:Bash|Edit|Write — every check below in one process, plus how the full local gate is started (stdin JSON)
nightgauge hook workflow-gate       # destructive git, push gate, secrets, sanitization; the OpenCode plugin runs these three separately
nightgauge hook careful-gate        # block prod-destructive cmds while /careful is on; in OpenCode, writes into NIGHTGAUGE_BIN's dir (#3622)
nightgauge hook stage-gate          # fence analysis stages from git/forge mutations (#4145)
nightgauge hook skill-usage         # PreToolUse:Skill — catalog telemetry (stdin JSON)
nightgauge hook sanitize-prompt     # PreToolUse:Task — prompt-injection screen (stdin JSON)
nightgauge hook stop-verify         # Stop hook (PLAN.md check)
nightgauge hook format              # PostToolUse:Edit|Write — format on save (stdin JSON)
nightgauge hook notify              # Notification hook (stdin JSON)
nightgauge hook inject-context
nightgauge hook check-deps
nightgauge hook check-version
nightgauge hook claude-statusline   # statusLine command — feeds the VS Code usage meter (#730)
```

`stop-verify` also takes `--emit-event [--session-id <id>] [--child]`, used
only by the OpenCode plugin when a session's execution ends
(`session.execution.succeeded` or `.failed` on 2.x). With it, the verdict code
(`complete`, `blocked`, `error` or `timeout`) is appended as one `stop_verify`
line to the run's OpenCode events file instead of being printed, and the
evaluation is bounded at 5 s. The plugin spawns this detached and never waits
on it, because a one-shot run shuts down right after its last session ends,
before the plugin could observe the verb's result — so the process that computes the verdict
is the one that records it (ADR-022, amendment 2026-09-15 #1810). Only the
verdict code is ever recorded, never the block reason.

**Every hook subcommand reads its payload from stdin and takes no required
flags.** Claude Code invokes hooks with the payload on stdin and no argv, so a
required flag makes the command exit before it runs — `format`,
`sanitize-prompt`, and `notify` each required one and had therefore never done
any work (#354). `--file`, `--input`, and `--message` remain as optional
operator overrides for manual invocation:

```bash
nightgauge hook format --file <path>            # manual: format one file
nightgauge hook sanitize-prompt --input <text>  # manual: screen raw text
nightgauge hook notify --message <msg>          # manual: send a notification
```

`hook notify` takes its title from `--event` when given, and otherwise from the
payload's `notification_type` (`permission_prompt`, `idle_prompt`,
`auth_success`, `elicitation_dialog`). An unknown or missing type gets the
generic "Nightgauge" title (#3137). Set `NIGHTGAUGE_NOTIFY_DISABLE=1` to send
nothing: the command reports `sent: false` with the reason. The real-binary
tests set it so a gate run never posts a desktop banner.

On macOS the banner posts through `nightgauge-notifier.app` (#3249), found
beside the binary like other shipped files: `dist/nightgauge-notifier.app` in
the VSIX, `bin/` in a checkout, or `$NIGHTGAUGE_SHIPPED_FILES_DIR`. Without it
the command reports `sent: false` with `nightgauge notifier not found`; run
`make darwin-notifier` and set `NIGHTGAUGE_SHIPPED_FILES_DIR` to the checkout.

#### `claude-statusline` — the Claude Max usage feed (Issue #730)

The one hook verb that is not a Claude Code _hook_. It is wired into the
`statusLine` setting, and it exists because of a gap in what nightgauge can
observe about its own provider.

The VS Code footer's usage meter renders a `UsageSnapshot`
([ADR 018](decisions/018-adapter-usage-quota-model.md)). For a Claude Max
subscriber the useful window is the five-hour or weekly allowance, and
`ClaudeRateLimitUsageProvider` (#709) produces exactly that — from the
`rate_limit_event` envelope on nightgauge's own `claude -p` stream. That
envelope is only observable **while a pipeline stage is streaming**. Between
runs there is no reading, the provider returns `null`, and the meter falls
through to `LocalTelemetryUsageProvider`'s dollar windows — figures that
describe pay-per-token billing, which is not how the operator's plan bills.

Claude Code's statusLine payload carries the same account-wide figure at rest:

```jsonc
"rate_limits": {   // subscribers only, after the session's first API response
  "five_hour": { "used_percentage": number, "resets_at": number },
  "seven_day": { "used_percentage": number, "resets_at": number }
}
```

Wiring this verb in as the `statusLine` command turns an occasional reading into
a continuous one, because Claude Code renders a status line constantly, in every
session, in every repository — including sessions nightgauge is not driving.
Unlike `rate_limit_event`, this is a documented input contract.

```bash
nightgauge hook claude-statusline                        # nightgauge's own line
nightgauge hook claude-statusline --delegate '<command>' # keep yours, still record
```

`--delegate` runs the operator's existing status line with the same stdin
payload and prints its stdout instead, so adopting the feed never costs a status
line they already had. The VS Code command
**Nightgauge: Show Claude Max Plan Usage in the Footer**
(`nightgauge.enableClaudeUsageStatusLine`) writes the setting, moving any prior
command into `--delegate`, and unwires by lifting it back out.

**Storage.** Readings land in `usage/claude-rate-limits.json` under the
machine-state directory (`NIGHTGAUGE_STATE_HOME`, then
`$XDG_STATE_HOME/nightgauge`, then `~/.nightgauge/state` on macOS,
`~/.local/state/nightgauge` on Linux; ADR-024 § 8) —
**account-scoped, not workspace-scoped**, because the allowance is one
account-wide pool and this writer runs in whatever directory the operator
happens to be in. `internal/usagestore` and the extension's
`ClaudeRateLimitStore` share that one file byte for byte; neither is
authoritative, so both merge per bucket on `observedAt` (newest wins) and both
write via temp-file + rename. A blind rewrite from either side would delete
buckets the other had recorded. The extension makes one exception, for a refusal
that carried no percentage: see point 3 of the #709 amendment in
[ADR 018](decisions/018-adapter-usage-quota-model.md).

**It never fails a render.** A malformed payload, an absent `rate_limits` block
(the normal state for a non-subscriber, and for a subscriber before the
session's first API response), an unwritable store, and a delegate that exits
non-zero all log to stderr, print a best-effort line, and exit 0. A status line
that errors is a status line the operator turns off.

**Confidence.** A statusline reading is never `measured`: it is observed outside
any streaming run, so it hydrates as `estimated` with an `observedAt` the
surfaces print as "as of HH:MM". Only the `rate_limit_event` path, mid-stream,
can claim to describe the present. A reading past its own `resetsAt` is dropped
rather than aged — that window has refilled, and nightgauge cannot know the
post-reset utilization.

#### PreToolUse output contract (#354)

Gate subcommands print Claude Code's PreToolUse schema, **not** the internal
`hooks.GateDecision` shape:

```json
{
  "hookSpecificOutput": {
    "hookEventName": "PreToolUse",
    "permissionDecision": "deny",
    "permissionDecisionReason": "Direct push to protected branch 'main' blocked by hooks.push_gate.protected_branches. ..."
  }
}
```

`decision` is a recognized top-level hook key, but its PreToolUse enum never
contained `allow`/`block`, so emitting `{"decision":"block"}` failed hook JSON
validation. Claude Code reports that as a _non-blocking_ error, so the tool call
proceeded — every gate decided correctly and was then discarded.

**An allow decision prints nothing.** Exit 0 with empty stdout is the documented
"no decision — continue through the normal permission flow". The alternatives
are both harmful: `permissionDecision:"allow"` _bypasses_ the permission system
and would auto-approve every `Bash`/`Edit`/`Write` the gate did not block, and
`"defer"` (Claude Code 2.1.89) pauses headless sessions for `-p --resume`
re-evaluation, which would stall pipeline runs.

`cmd/nightgauge/hook_output_schema_test.go` pins this contract so schema drift
fails CI rather than silently disabling a guard.

#### Hook diagnostics never touch stdout (#356)

The stdout contract above covers what the **binary** prints. Everything the
wrapper shell does before `exec` is equally load-bearing and was previously
untested: `claude-plugins/nightgauge/hooks/*.sh` sources `lib/guard.sh` first,
and a single stray byte written there prepends itself to the JSON document,
which Claude Code reports as a _non-blocking_ error — the #354 shape exactly.

Two rules, and one test that enforces them:

- **stdout** carries only the hook's JSON. `guard.sh` diagnostics
  (`[hook-skipped]`, `[hook-denied]`, `[stale-binary]`) never go there. The
  `announce` and `gate` missing-binary policies print hook JSON there, a
  `systemMessage` or a PreToolUse deny, and nothing else (#2765).
- **stderr is not a free channel either.** The Claude CLI surfaces hook stderr
  to the parent agent as a `stop-hook-error` notification regardless of exit
  code, and those notifications have caused agents to abort turns (#3262). So
  the default (`NIGHTGAUGE_HOOK_SILENT=true`) destination is the side-channel
  log at `${NIGHTGAUGE_HOOK_LOG:-$HOME/.nightgauge/hook-warnings.log}`, plus
  `nightgauge doctor` for anything an operator would go looking for. stderr is
  used only under `NIGHTGAUGE_HOOK_SILENT=false`, or for a blocking hook's
  hard failure, which the user must see.

`internal/hooks/guard_shell_test.go` runs the **real wrapper scripts**
through bash — PreToolUse, PostToolUse and Stop shapes, silent and verbose —
and asserts stdout is byte-identical to what the binary produced, including
byte-empty for a silent allow. `hook_output_schema_test.go` cannot cover this:
it invokes the cobra command in-process and never runs the shell.

##### Which binary the hooks run — the signed per-user shim

`guard.sh` resolves `$NIGHTGAUGE_BIN`, then PATH, then the development-only
repo and canonical-repo `bin/nightgauge` (`NIGHTGAUGE_DEV_REPO_BIN=1` plus a
verified core checkout, #2758), then the per-user shim
`~/.nightgauge/bin/nightgauge` (#2765), then `~/go/bin/nightgauge`.
`internal/doctor/binary_resolve.go` walks the same cascade, and
`binary_resolve_test.go` pins both to the same order (#277).

No rung is editor-specific. The `~/.vscode/extensions/nightgauge.nightgauge-*`
glob and its `extensions.json` install-record lookup (#356) were retired in
#2929: the extension links the shim to its own bundle on every activation, in
any editor, so the shim already names the installed build. A machine with the
extension but no shim, no PATH binary and no `~/go/bin` gets the
missing-binary policy, whose message says how to get the shim.

**Code signature (#2776, #3286).** On macOS the shim's target, followed
through symlinks, runs only when
`codesign --verify --strict -R='<req>'` verifies it against one pinned
requirement: Apple anchor, Developer ID intermediate, Developer ID Application
leaf, team `RZJPN7Y7BG`. A bare `--verify` is not enough, because an ad-hoc
re-signed tampered binary passes it. A refused or unresolvable shim is skipped
and the cascade continues to `~/go/bin`. `guard.sh` reports it once as
`[stale-binary] per-user shim <path> (target <target>) was not run: <reason>;
resolution fell through to running <path>` (or `to no binary`), with the usual
routing and last-line dedupe — see the Side-Channel Log Contract in
[docs/STOP_HOOK_AUDIT.md](STOP_HOOK_AUDIT.md#side-channel-log-contract). `doctor`
reports the same in its stale-binary finding. Other platforms carry no
platform signature, so there the shim is selected unchanged. Dev-install
builds are not Developer ID signed; resolve them through PATH instead.

##### The stale-build comparison

When an earlier rung wins and the shim's target verifies, `nightgauge doctor`
executes that target's `version` command and compares it with the resolved
binary's. A mismatch is a warning-only finding that names both versions, both
paths and the winning step. Matching versions, the same commit, an unversioned
`dev` build (#2201) and `NIGHTGAUGE_BINARY_ISOLATED` produce no warning. This
second exec stays in the on-demand doctor; `guard.sh` runs on every tool call
and does not pay for it. See [docs/DOCTOR.md](DOCTOR.md#ngd001).

#### `hook sanitize-prompt` — enforcement is opt-in

The `PreToolUse:Task` prompt-injection screen honors `sanitization.mode`, the
same setting `workflow-gate` already respects:

| Mode             | Behavior                                                                    |
| ---------------- | --------------------------------------------------------------------------- |
| `warn` (default) | Log the match to `sanitization.log` in the clone's logs directory and allow |
| `block`          | Deny the Task call with the matched pattern as the reason                   |
| `disabled`       | Skip screening entirely                                                     |

Repairing the stdin plumbing activated a hard-DENY guard that had **never once
run**. Its patterns — `ignore all previous instructions`, `you are now a `,
`new system prompt` — appear verbatim in legitimate orchestration and
prompt-engineering prompts, so defaulting to `block` would trade a dead guard
for one that silently blocks real work. Enforcement is therefore a deliberate
opt-in.

#### `hook stage-gate` — analysis-stage git/forge fence (#4145)

A `PreToolUse:Bash` check, run by `hook pre-tool-use`, that stops pipeline
**analysis** stages from advancing
git/forge state outside their mandate. Keyed on the active stage
(`NIGHTGAUGE_STAGE`, set by the adapters); outside a pipeline stage (env
unset) it is a no-op, and it fails **open** on any parse error.

Why: every stage's `SKILL.md` grants unscoped `Bash`, so an analysis subagent
could run any `git`/`gh` command. In incident #4142 an issue-pickup subagent
opened **and merged** a PR to `main`, bypassing every stage gate.

What it blocks, by stage (scope verified against what each stage legitimately
does — issue-pickup pushes the feature branch, feature-validate commits+pushes
validated work, so those are **not** fenced):

| Stage                                    | Forge PR/MR `create`/`merge`/`ready`, `issue close` | `git commit`/`merge`/`rebase`/`cherry-pick`/`revert` |
| ---------------------------------------- | --------------------------------------------------- | ---------------------------------------------------- |
| `issue-pickup`                           | blocked                                             | blocked                                              |
| `feature-planning`                       | blocked                                             | blocked                                              |
| `feature-validate`                       | blocked                                             | allowed (commits validated work)                     |
| `feature-dev` / `pr-create` / `pr-merge` | allowed                                             | allowed                                              |

Detection matches the real argv (env prefixes stripped, wrappers like `bash -c`
expanded), so words inside commit messages or `--body` payloads never trip it.
Read-only/edit forge verbs (`pr view|list|checks|comment`, `issue view|edit`)
stay allowed for every stage.

### Scheduled-Automation Cadence (#996)

**Every other detector in this product answers "did this run FAIL?". None
answered "did this run AT ALL?"** A workflow with zero runs has no failed run to
report; a stopped daemon logs no error. The whole class of "it quietly stopped"
was invisible — including to `doctor`, whose other arms are all _residue_
detectors (leaked worktrees, stale stashes, orphaned processes: things that
exist and should not).

That gap cost a 22-day autonomous-loop stall that every surface reported as
healthy, and with it 51 survival verdicts that aged toward `unobserved`.

`internal/cadence` holds the registry as **data the code reads**, not prose:

| Field          | Meaning                                                                                   |
| -------------- | ----------------------------------------------------------------------------------------- |
| `ID`           | stable identifier; findings key on it, so assert on this and never on a message substring |
| `Interval`     | how often evidence is expected                                                            |
| `Kind`         | where freshness evidence lives (`autonomous_state`, `workflow_run`)                       |
| `TriggerEvent` | the GitHub event whose runs prove the **schedule** fired                                  |
| `Remedy`       | the operator's next action, named concretely                                              |

`nightgauge doctor`'s `scheduled_automations` arm evaluates every entry and
reports three classes separately:

- **NEVER RAN** — no evidence has ever existed. Usually a schedule that was
  never valid: a cron on a non-default branch, a trigger that never matched.
- **STOPPED** — it ran, then went quiet past `DefaultStaleMultiple` (3×) its
  interval. Usually a dead process or an expired credential.
- **UNVERIFIABLE** — the probe could not tell. Reported, never treated as
  healthy: an unreachable API is not evidence that a cron fired.

Collapsing the first two into one "stale" verdict is a **worse** signal than
none, because it sends the operator to look at the wrong half.

**`TriggerEvent` is not a detail.** A workflow whose cron is broken but which
someone dispatched by hand _has runs_, so a check counting any run reads it as
healthy. `org-security-audit.yml` is exactly that shape — plenty of runs, every
one `workflow_dispatch` or `pull_request`, and its weekly cron has never fired.
The first version of this arm reported it healthy for that reason.

**Only this repository's own automations are built in.** A workspace's sibling
repos register through a `cadence:` block in `config.yaml`, which merges with
the built-ins:

```yaml
cadence:
  - id: nightly-smoke
    description: the daily smoke test against the deployed app
    interval: 24h # "7d" is accepted too
    repo: acme/widget # omit for this repo
    workflow: smoke.yml
    trigger_event: schedule # only a scheduled run proves the CRON works
    remedy: check the cron is on the default branch
```

A shipped product must not hardcode one workspace's repo slugs, and this
repository's public-core boundary independently forbids naming a private
companion repo in the tree — including in its own tracked `config.yaml`. An
operator registering a private repo's cron does it in an untracked config.

**A malformed entry is reported, never skipped.** A silently-dropped entry is an
automation the operator believes is watched and is not — this check's own
failure mode, reproduced one level up.

**Adding a scheduled workflow without registering it is the defect this exists
to prevent.** A cron nobody registered is a cron nobody will notice stopping —
which is how all four founding instances were found by a human looking directly
at them, none with an issue, none raising anything.

### Survival Operations (#4151)

The post-merge **survival outcome model** (spike #4134) records whether merged
code _held up_ on the base branch — distinguishing code that merged-and-survived
from code that merged-and-got-reverted/broke-main. This package
(`internal/intelligence/survival`) is **capture + detection only** and does no
calibration math itself. Feeding finalized verdicts into bias-safe calibration
(penalize proven reverts/breakage, weakly reward finalized survival once
enough data accrues) is implemented separately in
`internal/github/outcome_survival.go` — see
[OUTCOME_RECORDING.md#survival-calibration-issues-4152-4153](OUTCOME_RECORDING.md#survival-calibration-issues-41524153).

```bash
nightgauge survival sweep                 # finalize due pending records (revert/breakage detection)
nightgauge survival sweep --window-days 7 # override the observation window
nightgauge survival list                  # show captured records (JSON)
nightgauge survival list --verdict pending
```

`survival sweep` prints one JSON object. When `errors` is above zero, `errorDetails`
has one string per failed record, `<step> <owner/repo>#<pr> (<merge SHA>): <error>`,
where the step is `observe` or `finalize`. The record stays pending, the next sweep
retries it, and the exit code is still `0`. The autonomous sweep logs the same
entries, the post-merge hook prints each as a stderr warning, and the
`survival.sweep` doctor remedy returns them as its error.

**Capture** appends a `pending` survival record keyed on the merge commit SHA
(the #4133 breadcrumb) for every **single-issue squash merge** — epic-umbrella
PRs are skipped (ambiguous N→1 attribution). The record is written to
`survival-records.jsonl` in the clone's pipeline state directory (append-only; a terminal line
supersedes its pending line on fold).

Every record also carries the **immediate** post-merge observation of the base
branch (#1249) — `main_check_verdict` (`green` | `red` | `pending` |
`no_checks` | `error` | `skipped`) and `main_check_failing` — written by the same
hook that seeds it, from a bounded poll of the merge commit (since #2055: its
tree against the merged PR head's, the head's required checks, and the checks
still running on the merge commit itself)
(`nightgauge hook post-merge --main-check-wait <duration>`, default 20m; `0` is
one read). It is distinct from `verdict`, which the sweep decides days later
from reverts and ancestry-correlated breakage: a record can be
`main_check_verdict: red` and still finalize `survived` if main was fixed
forward. See
[PR_MERGE_STAGE.md § Post-merge verification](PR_MERGE_STAGE.md#post-merge-verification-of-the-base-branch-1249).

"Automatic" was too strong, and the gap it hid cost the whole evidence base
(#1019). Capture has **one writer per merge path**, and each depends on a
contract nothing was checking:

| Path         | Caller                                      | What it must get right                                          |
| ------------ | ------------------------------------------- | --------------------------------------------------------------- |
| Go scheduler | in-process, `scheduler.go` post-merge       | rooted at `s.workspaceRoot`                                     |
| Extension    | `HeadlessOrchestrator.invokePostMergeHook`  | must pass **`--pr`** and **`--workdir`** (see below)            |
| Hand merge   | the operator's `nightgauge hook post-merge` | must pass `--pr`; `AGENTS.md` mandates this on every hand merge |

Two argv contracts decide whether a record exists at all:

- **`--pr` is not optional for capture.** `hooks.EvaluatePostMerge` only fetches
  the merge SHA and `mergedAt` when a PR number is given, and `SurvivalEligible`
  requires both. Omit it and the seeding block is reached and gated off — no
  record, no error, no trace. The extension omitted it for the life of the
  feature, which is why a 113-run history carried an empty store.
- **`--workdir` decides which journal is written.** It defaults to the process
  cwd. The extension spawns the hook inside the run's git **worktree**, which
  post-merge cleanup deletes moments later, so without this flag the record is
  written and then destroyed — and it would never have been launch-rooted, which
  is where `FinalizeDueSurvivalRecords` looks for it.

`nightgauge doctor`'s **`survival_coverage`** arm is the detector for this
class: recorded runs with an empty journal. It exists because `survival_backlog`
reads _pending_ records and therefore returns a clean bill for a store a dead
writer left empty — indistinguishable from a young workspace.

**Finalize** runs on **three** paths, and the count matters (#992). Until then
there was exactly one automatic caller — the autonomous reconcile sweep — and it
was gated on the loop being `running`, on free dispatch slots, **and** on graph
freshness. The record _writer_ meanwhile ran on every pipeline run. Producer
always, consumer almost never:

| Path                         | When                                                      | Requires autonomous mode? |
| ---------------------------- | --------------------------------------------------------- | ------------------------- |
| `nightgauge hook post-merge` | every hand merge — the routine path `AGENTS.md` mandates  | **no**                    |
| Autonomous reconcile pass    | every ~5 min while the loop runs, **above** the slot gate | yes                       |
| `nightgauge survival sweep`  | manual / CI                                               | no                        |

All three call `github.FinalizeDueSurvivalRecords`, one implementation. The
sequence (sweep → feed `FinalizedRecords` into calibration, best-effort) had been
written out once per caller and two copies had already drifted in what they
logged.

**Lateness destroys verdicts rather than delaying them.** A record never
re-observed by `2 × window` folds to `unobserved`, which is explicitly _no
evidence_. This workspace accumulated 51 due records — the oldest a month past
its window — while every check reported green. `nightgauge doctor` now carries a
`survival_backlog` arm that reports records pending past `2 × window` before they
age out; it is the first doctor arm that detects an **absence** rather than
residue (every other arm reports leaked worktrees, stale stashes, orphaned
processes — things that exist and should not).

Each due record (window elapsed) is finalized deterministically:

| Verdict      | Trigger                                                                                     | Signal                      |
| ------------ | ------------------------------------------------------------------------------------------- | --------------------------- |
| `reverted`   | a `This reverts commit <sha>` commit on the base branch                                     | negative (proven)           |
| `broke`      | an ancestry-correlated main-CI failure (descendant of the merge **and** green at the merge) | negative (proven)           |
| `survived`   | window elapsed, no revert/breakage observed                                                 | weak-positive               |
| `unobserved` | never re-observed by `2 × window` (e.g. low-traffic repo), or merge commit unresolvable     | **none** — never `survived` |

Negative evidence (`reverted`/`broke`) is acted on immediately, regardless of the
window; the positive path is window-gated and ages out to `unobserved` past
`2 × window` so unexercised code is never miscounted as survived. Detection never
treats "main is red" as proof on its own. Window default: 7 days
(`pipeline.survival.window_days`).

When the forge reports the base branch or the merge commit missing (404/422), the
sweep checks the default branch instead (#4065). A commit that reached it is
observed there. One that did not, such as a PR merged into a since-deleted epic
branch, finalizes `unobserved` at once with `evidence: merge-commit-unresolvable`,
and `evidence_detail` names the commit. Any other failure, including a repository
the token cannot read, counts as an error and leaves the record pending.

### Intelligence Subcommands

`learn tune` reads the learning corpus and emits `{calibration, tuning}`.
`calibration.sizeAccuracy` / `.modelAccuracy` are `null` when their
`sizeSamples` / `modelSamples` denominator is 0 — no row carried both halves of
that pair — and `tuning` then reports `skipped` instead of adjusting a parameter
toward its target from a substituted `0.0` (#304).

`size_accuracy` is the command's tuning target. Current writers capture the
non-circular insertion+deletion count **pre-merge** at `pr-create` exit, bucket
it through the `github.OutcomeService.getActualSizeBucket` thresholds, and write
`actualSize` to the learning corpus. A corpus with measured predicted/actual
rows is tuned and appended to `tuning-audit.jsonl`; a corpus containing only
legacy rows, pre-`pr-create` failures, or rows without a size prediction emits
`{"param":"size_accuracy","measurableToday":true,"skipped":…}` instead.
`modelAccuracy` remains report-only. See
[SELF_IMPROVEMENT_LOOP.md § Outcome Recording](SELF_IMPROVEMENT_LOOP.md#outcome-recording).

```bash
nightgauge learn tune [--workdir <path>]
nightgauge learn audit
nightgauge suggest                  # stdin: findings JSON
nightgauge failure classify --stage <stage> --stderr <text>
nightgauge teams calculate-waves    # stdin: issues + deps JSON
nightgauge teams detect-deps        # stdin: issues JSON
nightgauge teams split-budget       # stdin: issues JSON
nightgauge teams detect-conflicts   # stdin: issues JSON

# Complexity-model lifecycle and recording
nightgauge outcome init [--workdir <path>]
nightgauge outcome record --issue <N> --pr <N> --model <id> \
  --predicted-size <XS|S|M|L|XL> --actual-lines <N> [--type <type>] \
  [--workdir <path>]

# Loop effectiveness analysis (Issue #3086, audit row B28)
nightgauge intelligence loop-verdicts [--workdir <path>] [--period <days>]

# Focus-aware proposal ranking (Issue #3086, audit row B28)
nightgauge focus rank --proposals <file> [--lens <name>]
```

#### `nightgauge intelligence loop-verdicts`

Analyzes self-improvement loop effectiveness by reading pipeline data files
and returning deterministic verdicts per loop.

**Usage**: `nightgauge intelligence loop-verdicts [--workdir <path>] [--period <days>]`

**Flags**:

| Flag        | Default | Description                            |
| ----------- | ------- | -------------------------------------- |
| `--workdir` | cwd     | Workspace root for data file discovery |
| `--period`  | 30      | Analysis window in days                |

**Output** (JSON):

| Field            | Type           | Description                                                      |
| ---------------- | -------------- | ---------------------------------------------------------------- |
| `v`              | `1`            | Schema version                                                   |
| `compositeScore` | `int 0-100`    | Weighted sum: closing=+20, stalling=+5, degrading=-10, no-data=0 |
| `healthBand`     | `string`       | `highly-effective` / `working` / `needs-attention` / `urgent`    |
| `loops`          | `[]LoopResult` | Per-loop verdict (loop, verdict, points, reason, evidence)       |
| `period`         | `int`          | Analysis period in days                                          |
| `generatedAt`    | `time`         | UTC timestamp of generation                                      |

**Loop verdicts**: `closing` / `stalling` / `degrading` / `no-data` / `bootstrapping`

**Data files read**, in the clone's pipeline state directory
(`nightgauge layout path pipeline`; missing files → `no-data` verdict, not an
error):

- `assessments/*.json` — skill-drift loop
- `history/outcomes.jsonl` — calibration + cost + reliability loops.
  **Per-repo**, rooted at the run's TARGET repo — the same root as the run record
  the outcome is derived from (#215/#232), and the same root `--workdir` reads
  that repo's run history from. Written by `Scheduler.recordOutcome` on the
  autonomous path and by the `pipeline.notifyComplete` handler in
  `internal/ipc/server.go` on the extension path (#304); both skip
  blocked-dependency deferrals (#305) and `network_unavailable` failures
  (#3296) — the scheduler keys both on `terminal_failure_kind`, the extension
  keys the deferral on `outcome_type` because #305's override clears the kind.
  The scheduler also skips a partial-delivery no-op, on its structured booking,
  and the handler does when the completion carries `partialNoOp` (#3487).
  Neither writes to the IPC server's `workspaceRoot`: that is a mutable pointer to the
  workspace's ACTIVE repo (reassigned by `workspace.setRoot`), so an outcome
  filed there lands in whichever repo happened to own the focused editor.
  Both writers derive the predicted/actual pairs through the shared helpers in
  `internal/orchestrator/outcome_semantics.go`; the calibration loop counts a row
  toward its accuracy only when BOTH halves of a pair are non-empty, reports the
  denominator as `measuredPredictions` (split into `sizePairsMeasured` /
  `modelPairsMeasured`), and returns `no-data` (never `0.0%`) when nothing in the
  period is measurable. Its `recentAccuracy` is the newest 10 measurable
  COMPARISONS — capped at half the period's comparisons so the window is always a
  proper trailing slice and the `closing` / `degrading` branches stay reachable
  at real corpus density. `sizePairsMeasured` is 0 on every corpus the current
  code produces (nothing writes `actualSize`), and the evidence says so
  explicitly rather than letting an unmeasurable pair look like a measured zero.
  See
  [SELF_IMPROVEMENT_LOOP.md § Outcome Recording](SELF_IMPROVEMENT_LOOP.md#outcome-recording).
- `health/trends.jsonl` in the checkout's directory
  (`nightgauge layout path checkout health/trends.jsonl`) — health-monitoring loop.
  This is the one health series (one schema-2 entry per pipeline run). An absent
  series is reported as `no-data` with the path named; an entry whose
  `overall_score` is `null` is counted in `unscoredEntries` and never averaged
  as 0.

**Exit codes**: 0 success, 1 error (non-zero workspace root)

**Example output**:

```json
{
  "v": 1,
  "compositeScore": 50,
  "healthBand": "needs-attention",
  "loops": [
    {
      "loop": "skill-drift",
      "verdict": "no-data",
      "points": 0,
      "reason": "no assessment records found"
    },
    {
      "loop": "calibration",
      "verdict": "no-data",
      "points": 0,
      "reason": "no outcome records found"
    }
  ],
  "period": 30,
  "generatedAt": "2026-05-16T00:00:00Z"
}
```

---

#### `nightgauge focus rank`

Ranks improvement proposals by focus lens keyword alignment and adjusts
priorities using the same rules as `continuous-improvement` Phase 4.

**Usage**: `nightgauge focus rank --proposals <file> [--lens <name>]`

**Flags**:

| Flag          | Default     | Description                                                         |
| ------------- | ----------- | ------------------------------------------------------------------- |
| `--proposals` | (required)  | Path to JSON array of proposal objects                              |
| `--lens`      | active lens | Lens name; defaults to active lens from the checkout's `focus.yaml` |

**Proposal input schema** (array of):

```json
{
  "id": "ci-001",
  "category": "skill-fix",
  "priority": "medium",
  "loop": "skill-drift",
  "loopVerdict": "degrading",
  "title": "...",
  "description": "..."
}
```

**Output** (JSON):

| Field       | Type         | Description                                                               |
| ----------- | ------------ | ------------------------------------------------------------------------- |
| `v`         | `1`          | Schema version                                                            |
| `lens`      | `string`     | Lens name applied                                                         |
| `proposals` | `[]Proposal` | Re-ranked proposals with `focus_aligned` and `focus_keywords_matched` set |

**Priority adjustment rules** (same as SKILL.md Phase 4):

- Aligned + degrading loop → bump priority one tier up
- Not aligned + stalling loop → bump priority one tier down
- Hard constraint: degrading loop proposals never go below `high`
- Hard constraint: reliability/security category proposals always retain at least `high`

### Pipeline Gates

Preflight gates invoked by pipeline skills. Each emits structured JSON via
`--json` and uses the convention `0=pass, 1=block, 2=config error`.

### Size Prediction

```bash
# Predict complexity size label for an issue from its metadata
nightgauge size predict <issue-number> [--owner ORG] [--repo REPO] [--json]
# Fetches the issue, runs it through the complexity.Estimator, and returns a Score.
# JSON output schema: { "value": N, "sizeLabel": "XS|S|M|L|XL",
#   "confidence": "low|medium|high", "reasoning": "..." }
# Human-readable output: "Issue #N: M (score=6/10, confidence=high) — detailed description"
# Determinism audit: SKILL_DETERMINISM_AUDIT.md row B23
```

### Pipeline Gates

```bash
# Issue size gate — invoked by issue-pickup
nightgauge size-gate check --issue <N> [--config <path>] [--json] \
  [--context-window <tokens> | --adapter <a> --model <m>]

# Largest issue size a model's context window admits (ADR-023 capacity table)
# — invoked by issue-create Phase 2.85
nightgauge size-gate capacity [--adapter <a> --model <m> | --context-window <tokens>] [--json]

# Baseline-CI dependency gate — invoked by issue-pickup (Issue #3004)
nightgauge baseline-gate check --issue <N> [--branch main] [--config <path>] [--json] [--pause-queue=true]
nightgauge baseline-gate promote [--branch main] [--config <path>] [--json]

# Native blockedBy dependency gate — invoked by issue-pickup (Issue #231)
nightgauge deps-gate check --issue <N> [--json] [--pause-queue=true]
nightgauge deps-gate promote [--json]

# Scope-drift gate — invoked by pr-create Phase 2.6 for type:docs / type:chore (Issue #3040)
nightgauge scope-drift check --issue <N> [--config <path>] [--workdir <path>] [--issue-type docs|chore] [--json]

# Version-downgrade gate — invoked by feature-validate Phase 2.6 (Issue #3042)
nightgauge version-downgrade check [--issue <N>] [--baseline main] [--config <path>] [--workdir <path>] [--allow-override] [--json]
```

**`baseline-gate check` and `deps-gate check` exit codes**: `0` allow, `1`
deferred (the queue item is paused and issue-pickup posts the deferral
comment), `2` could not run, with one `could not run:` line on stderr (#1700,
#2442). Exit 2 is never a deferral. issue-pickup continues past the baseline
gate on it, and stops the pickup at the dependency gate, whose blockers may
be open.

**`size-gate` capacity (#1655)**: `--context-window`, or `--adapter`/`--model`
(given together; either alone is an error; resolved to the window the
scheduler would dispatch with), adds a capacity
check to `size-gate check`: an issue whose `size:*` label exceeds the cap the
ADR-023 capacity table gives that window is rejected, with a recovery of
`decompose`, or `requires human decomposition` when its body carries
`<!-- nightgauge:capacity-decomposed -->`. Without those flags the gate is
unchanged. `size-gate capacity --json` prints `{adapter, model,
context_window, window_known, max_size}`; with no model flags it reports the
repository's feature-dev target (on opencode, the machine-tier
`opencode.model`). An unknown window reports `max_size: ""` and logs
`capacity: window unknown`. Under `pipeline.size_gate.routes.reject_action:
soft-route`, `check` allows an over-capacity issue on the first
`routes.capacity_fallback_models` entry whose window admits it and prints it
as `routed_model`.

**`scope-drift check` flags**:

| Flag           | Description                                                                                        |
| -------------- | -------------------------------------------------------------------------------------------------- |
| `--issue`      | GitHub issue number to evaluate (required).                                                        |
| `--config`     | Path to `config.yaml`. Default: `.nightgauge/config.yaml`.                                         |
| `--workdir`    | Workspace root; `dev-{N}.json` is read from its clone's pipeline state directory. Default: cwd.    |
| `--issue-type` | Override inferred issue type (`docs` \| `chore`). When set, skips the type-label lookup on GitHub. |
| `--json`       | Emit JSON `{ status, allowed, drifted_files, allowed_files, reason, ... }`.                        |

The gate reads `dev-{N}.json.files_changed` (created + modified) and matches
each path against `pipeline.scope_drift_gate.allowlist_docs` /
`allowlist_chore`. Drift events emit a `scope_drift_detected` pipeline event
(best-effort) and append to this checkout's `scope-drift-stats.json`
(`nightgauge layout path checkout scope-drift-stats.json`).
See [docs/CONFIGURATION.md#pipelinescope_drift_gate-issue-3040](CONFIGURATION.md#pipelinescope_drift_gate-issue-3040).

**`version-downgrade check` flags**:

| Flag               | Description                                                                                                |
| ------------------ | ---------------------------------------------------------------------------------------------------------- |
| `--issue`          | GitHub issue number for label bypass + `dev-{N}.json` lookup. Optional — gate runs without it for CLI use. |
| `--baseline`       | Baseline branch to compare against. Default: `main`.                                                       |
| `--config`         | Path to `config.yaml`. Default: `.nightgauge/config.yaml`.                                                 |
| `--workdir`        | Workspace root for file lookup. Default: cwd.                                                              |
| `--allow-override` | Force-bypass the gate (equivalent to `allow_downgrade=true` in `dev-{N}.json`).                            |
| `--json`           | Emit JSON `{ status, allowed, bypassed, downgrades[], reason, ... }`.                                      |

The gate reads the working tree's `tsconfig*.json` (current directory only,
non-recursive) and `package.json`, fetches the baseline versions of the same
files via `git show <branch>:<path>`, and reports any of:

- `compilerOptions.target` moved to a lexicographically-older value
- `compilerOptions.lib` lost an entry or replaced one with a smaller entry of
  the same family (e.g. `ES2022` → `ES2021`)
- `dependencies` / `devDependencies` / `peerDependencies` range minimum
  decreased (semver)
- `engines.node` minimum decreased (semver)

Bypassed when the issue carries the configured bypass label (default
`version:downgrade-allowed`) or when `dev-{N}.json` sets
`allow_downgrade: true`. Default config is **disabled** — opt in via
`pipeline.version_downgrade_gate.enabled: true`.

### Evidence of Execution — `gate check-test-execution` (Issue #1261)

```bash
# In-stage: fail while the stage can still fix it (feature-validate Step 2.5)
nightgauge gate check-test-execution --issue <N> [--workdir <path>] [--base <ref>] [--json]

# Writer: record that a specific test file was actually executed
nightgauge gate record-test-execution --issue <N> --file <path> --outcome pass|fail \
  [--command "<the command you ran>"] [--detail <note>] [--workdir <path>]
```

**What it answers.** Not "did the tests pass" — the quality gates already ask
that — but _of the test files this change adds, does the repo's own test command
even reach them?_ A suite the configured command structurally cannot run has
never been executed by anything, so a green run says nothing about it.

That was silently true three times running. In a downstream Flutter app, three
sibling issues each added a suite under `integration_test/app_e2e/` carrying
`@Tags(['app-e2e'])`, validated by a stage whose test command passes
`--exclude-tags=app-e2e`. All three merged green, all three failed on every
nightly sweep for five weeks, and two of the defects eventually found were
assertions that could not have passed on any correct run — they would have died
the first time the suite executed.

**How a file is judged excluded.** Detection is pluggable
(`testexec.Detector`); Dart/Flutter ships first and reports three mechanisms:

| Mechanism              | Meaning                                                             |
| ---------------------- | ------------------------------------------------------------------- |
| `excluded-tag`         | the file declares a tag the command passes to `--exclude-tags`/`-x` |
| `tag-filter`           | the command restricts to `--tags`/`-t` the file does not satisfy    |
| `outside-target-paths` | the file is under none of the command's path targets                |

The third matters as much as the first: `flutter test` with no path argument
runs `test/` and nothing else, so anything under `integration_test/` is
unreachable regardless of its tags.

**Where the command comes from.** Re-resolved on every run — an explicit
`pipeline.test_execution.command`, else `scan.SelectTestCommand`, else a
`pubspec.yaml` → `flutter test` fallback that `scan` does not model. A repo that
changes its exclusions is therefore re-evaluated rather than grandfathered
against a value captured when the gate first saw it. Indirect entry points are
expanded one level, because `make test` and `npm test` carry no flags at all and
the exclusion lives in the recipe.

**The record.** `record-test-execution` appends to
`test-execution-{N}.jsonl` in the clone's pipeline state directory:

```json
{
  "v": 1,
  "file": "integration_test/app_e2e/setup_flow_test.dart",
  "outcome": "pass",
  "command": "flutter test --tags=app-e2e integration_test/app_e2e/setup_flow_test.dart",
  "recorded_at": "2026-09-01T12:00:00Z"
}
```

It names the command _as run_, not the command that should have been run: the
failure this gate prevents is a claim about execution nobody checked against an
execution, and a record carrying only an assertion would reproduce it one layer
up. Only `pass` satisfies the check — `fail` is honest and still not a validated
suite. The check also writes a `test_execution` block into `validate-{N}.json`,
which is where epic #12's artifact manifest gains a mirror when that contract
lands (one writer, two sinks — see `testexec.ApplyToValidateContext`).

**Silence is the design.** No changed test files, no resolvable command, no
detector for the ecosystem, a command that excludes nothing, an unresolvable
diff, an unreadable config: every one exits 0 with no output. There is
deliberately no enable/disable flag — the check is already inert wherever it has
nothing to say, so a switch could only ever silence a true finding, which is the
behaviour that let five weeks of red sweeps pass as validated.

`FeatureValidateGate` re-runs the identical check after the stage exits, so
skipping the in-stage verb does not skip the gate — it only moves the failure to
where the stage can no longer fix it. See
[docs/STAGE_GATES.md § Evidence of execution](STAGE_GATES.md#evidence-of-execution-1261).

### Ad-hoc Failure Triage (Issue #1262)

```bash
# Has this check ever been green?
nightgauge ci history --repo <owner/repo> --workflow <file> [--branch <b>] [--limit 100] [--json]

# Write a triage record and validate it against the contract
nightgauge triage record [--file <path>|-] [--workdir <path>] [--json]
nightgauge triage check --id <record-id> [--json]
nightgauge triage list
```

**The problem.** Every skill is issue-driven, and an unowned red CI job has no
issue behind it, so no pipeline stage can act on it. A nightly E2E sweep stayed
red on every run for five weeks while merge after merge went green, because the
sweep was a non-required check. `nightgauge-check-triage` is the entry point for
"this check is failing — find out why and fix it"; these verbs are the parts of
it that must not depend on a model.

**`ci history` — never-green is not a regression.** The distinction changes what
the whole investigation is looking for: a check that has never passed has no
"what changed" to find, and a session that assumes otherwise spends itself
bisecting a history in which nothing was ever different. The verb reports
`ever_passed`, the last success, the consecutive-failure count, and a verdict
phrased so a never-green check cannot be described as a regression. It sorts the
run window by `created_at` itself rather than trusting the API's order, because
"consecutive failures counted back from the newest run" is wrong in exactly the
silent way if the slice arrives reversed.

**`triage record` — the discipline, as a schema.** Two earlier attempts at that
same investigation produced confident diagnoses derived from reading source
rather than observing the running system, and both shipped code encoding the
guess: a magic-link redelivery retry that would have re-hidden the real bug the
moment anyone fixed it, and a cold-restart probe that reported "no session was
persisted" about a session that had persisted, misdirecting the following
session for its entire duration. Both passed review because both were framed as
instrumentation. Prose could not tell them from a grounded report; a schema can.

A record is rejected unless it:

| Requirement                                              | Why                                                                                                                           |
| -------------------------------------------------------- | ----------------------------------------------------------------------------------------------------------------------------- |
| answers `history.checked`                                | a never-green check is not a regression, and the wrong answer reframes everything downstream                                  |
| carries evidence for a claimed reproduction              | otherwise it is a claim of reproduction, not a reproduction                                                                   |
| names ≥1 **falsified** hypothesis with the observation   | several explanations always fit; the survivor is the one whose rivals were ruled out by something seen                        |
| refuses a fix when nothing reproduced                    | an investigation that cannot make the failure happen cannot tell a fix from a coincidence — it files a `type:spike` and stops |
| states `test_fails_without_fix`, or why there is no test | a test that passes either way is decoration, and decoration shipped as coverage tells the next person the case is guarded     |
| links a tracking issue for a landed fix                  | otherwise the work exists only in a session transcript                                                                        |

Records land in `triage/checks/<id>.json` in the checkout's directory
(`nightgauge layout path checkout triage/checks`) — per checkout rather than in
the clone's `pipeline/`, because an ad-hoc triage has no issue number to be
scoped by, and under `checks/` because `triage/` is a **shared**
generated-reports directory that `backlog-groom` and the skills' `runs.jsonl`
already occupied (#1269). Writing flat into it made `triage list` report
grooming reports as records and `triage check` emit a confident, entirely false
contract-violation list against one. `List` additionally returns only files that
parse as a `v1` record, and `Read` rejects a document carrying any other schema
version rather than decoding it to all-zero fields and validating that — any
JSON object unmarshals successfully, so "it parsed" is not evidence it is a
record. **An invalid record is still written**, and the exit code
carries the verdict: refusing to persist a failing investigation would destroy
the record of what was tried, which is the part the next session needs most, and
would push the author toward writing whatever the validator accepts rather than
what happened.

### Knowledge Base Operations

```bash
# Scaffold a workspace-level knowledge directory
nightgauge knowledge workspace-create <category> <slug> [flags]

# Examples
nightgauge knowledge workspace-create product my-feature
nightgauge knowledge workspace-create cross-repo auth-flow --repos nightgauge,acme-platform
nightgauge knowledge workspace-create product my-feature --json
nightgauge knowledge workspace-create product my-feature --workdir /path/to/workspace
```

**Flags:**

| Flag              | Description                                                                       |
| ----------------- | --------------------------------------------------------------------------------- |
| `--repos <names>` | Repo names for YAML frontmatter (repeatable; also accepts comma-separated values) |
| `--json`          | Output result as JSON                                                             |
| `--workdir <dir>` | Starting directory for workspace detection (default: cwd)                         |

**Categories:** `product`, `cross-repo`

**Workspace detection:** walks up from cwd (or `--workdir`) until `.vscode/nightgauge-workspace.yaml` is found.

**Idempotent:** re-running returns the existing path without overwriting files. JSON output includes `"skipped": true`.

**Output (text):**

```
Created: .nightgauge/knowledge/product/my-feature
  + PRD.md
  + decisions.md
```

**Output (JSON):**

```json
{
  "knowledge_path": ".nightgauge/knowledge/product/my-feature",
  "prd_path": ".nightgauge/knowledge/product/my-feature/PRD.md",
  "decisions_path": ".nightgauge/knowledge/product/my-feature/decisions.md",
  "skipped": false,
  "files_created": ["PRD.md", "decisions.md"]
}
```

=======

# Remove knowledge directories containing only boilerplate content

nightgauge knowledge prune-empty [--issue N] [--json]

# Regenerate PRD.md for an issue from the latest GitHub issue body

nightgauge knowledge regenerate <issue-number> [--knowledge-path PATH] [--dry-run] [--json]

````

**prune-empty notes**: Scans `.nightgauge/knowledge/` and removes
issue-scoped directories whose `.md` files are all boilerplate (< 30 non-boilerplate
characters). Use `--issue N` to limit to a single issue. `--json` outputs
`{ "pruned": ["..."] }`.

**regenerate notes**: Fetches the issue body from GitHub (`gh issue view`) and
rewrites `PRD.md` with fresh `## Summary`, `## Acceptance Criteria`, and
`## Technical Notes` content. Existing YAML frontmatter (`created`, `tags`,
`related_issues`) is preserved; `updated` is bumped. `decisions.md` is never
touched. Use `--dry-run` to preview without writing. `--json` outputs
`{ "regenerated": true, "files_updated": [...], "prd_updated": true, "decisions_preserved": true, "timestamp": "..." }`.

### Validation and Health

```bash
nightgauge validate [--category hooks] [--json]
nightgauge health trends [--limit N] [--json]
nightgauge health gate-metrics [--json]
```

### Health Subcommands

Read the health series and gate evaluation hooks.

#### `health trends`

```bash
nightgauge health trends [--limit N] [--json]
```

Reads the last N entries of the one health series, `health/trends.jsonl` in the
checkout's directory (`nightgauge layout path checkout health/trends.jsonl`).
The extension appends exactly one entry per completed pipeline run, computed by
the SDK's `HealthAnalysisEngine`; the dashboard's headline score is the latest
entry. See
[HEALTH_MONITORING.md § The health series](HEALTH_MONITORING.md#the-health-series).
Malformed lines, and lines of any schema other than `2`, are skipped with a
warning to stderr (non-fatal).

The text output prints `N/A` for an entry whose `overall_score` is `null` (no
dimension had data) and names how many dimensions a score is made of, for
example `Score: 83 good (6/8 dimensions)`. With no entries it names the file it
read.

| Flag | Default | Description |
|------|---------|-------------|
| `--limit N` | 50 | Last N entries. `0` returns all. |
| `--json` | false | Output as JSON array. |

**JSON output schema:**

```json
[
  {
    "schema_version": "2",
    "timestamp": "2026-04-29T10:30:00Z",
    "run_id": "run-abc123",
    "issue_number": 3070,
    "overall_score": 83,
    "status": "good",
    "dimensions": {
      "reliability": 92,
      "cost-health": 75
    },
    "excluded_dimensions": {
      "skill-drift": "no skill-effectiveness records in the period"
    },
    "significant_findings": ["Cost spike detected"]
  }
]
```

`overall_score` is `null` and `status` is `"no-data"` together, exactly when no
dimension had enough data. `dimensions` holds only the dimensions that
contributed; every other dimension is in `excluded_dimensions` with its reason.

#### `health gate-metrics`

```bash
nightgauge health gate-metrics [--json]
```

Reads the clone's cross-run gate history `logs/gate-metrics.jsonl`
(`nightgauge layout path logs gate-metrics.jsonl`), which `gate record-metric`
appends to from every checkout and linked worktree, so records survive worktree
cleanup. Malformed lines are skipped with one summary warning. It groups by `gate_name`, and
computes hit rates. Output is deterministically sorted by gate name.

| Flag | Default | Description |
|------|---------|-------------|
| `--json` | false | Output as JSON array. |

**JSON output schema:**

```json
[
  {
    "gate_name": "size-gate",
    "invocations": 145,
    "catches": 8,
    "skipped": 0,
    "hit_rate": 0.055,
    "average_duration_ms": 234.5
  }
]
```

### Inquiry Scorecard (Issue #2911)

```bash
nightgauge inquiry scorecard                 # human summary, platform default window
nightgauge inquiry scorecard --window 7d --json
```

Reads the platform's inquiry scorecard (`GET /v1/inquiry/scorecard`) through
the running daemon, since the route takes a signed-in session and only the
daemon holds one. `--json` prints the platform's object unchanged; the summary
formats its numbers and computes none. Exit codes: `0` read (or no answers in
the window), `1` platform error, `3` no daemon reachable, `4` no platform
configured, `5` not signed in.

### API Usage — The GitHub Request Ledger (Issue #843, always-on in #1347)

```bash
nightgauge api-usage --since 1h              # the ledger is already recording
nightgauge api-usage --by op --top 5 --json
nightgauge api-usage --since 1h --resource graphql   # just the pool that runs out
nightgauge api-usage --since 1h --identity user:octocat  # one identity's bucket
nightgauge doctor                            # the `github_api_budget` arm
```

Every attempt to cut this product's GitHub API consumption before #842 reasoned
from a code audit: count the call sites, multiply by an assumed cadence. That
method cannot price a call, and the price is the whole story — **a ProjectV2
board read costs 17 GraphQL points per 100-item page, and almost everything
else costs 1**. An audit that treats both as "a call" is off by 17× on the only
line item that matters.

The ledger records at the one place that sees every request with its real
price: `rateLimitHeaderTransport.RoundTrip`, which already wraps both REST and
GraphQL for the ETag layer (#486). Each JSONL record carries:

| Field | Meaning |
| --- | --- |
| `kind` | The resource GitHub billed, from `X-RateLimit-Resource` — its truth, not our guess from the URL |
| `cost` | Points billed: the drop in `X-RateLimit-Remaining` since this process's previous call on that resource |
| `caller` | The first stack frame outside `internal/github` — the code an operator can delete or throttle |
| `identity` | Whose bucket paid: `app:<slug>`, `user:<login>` or `unknown` — the credential owner, never the token (#2087). Records written before the field read as `unknown` |
| `op` | GraphQL operation name, or the first selected field for the anonymous documents the struct client sends |
| `cached` | The request was answered `304` from the ETag cache: free |

`cost` is 0 for the first call on a resource (no baseline) and for a window
reset (remaining goes up — not a refund). `cached` is stamped where the 304 is
still visible, because the transport rewrites it to 200 before the response
reaches the caller.

Disabled, the whole path is one nil check per request. Enabled, a write failure
is swallowed: instrumentation that can fail a pipeline run is worse than none.

#### Always-on, and why (Issue #1347)

The ledger shipped opt-in, behind `NIGHTGAUGE_GITHUB_API_LOG=1`. That made it
useful to exactly one operator: the one who predicted, in advance, that they
would need it. **Every quota exhaustion this workspace has hit was
unattributable after the fact** — the instrument that prices a call was off
while the spending happened, and an exhaustion is not reproducible on demand.
The idle burn that causes one takes an hour of a real daemon against a real
board, so "switch it on and try again" is not a diagnosis; it is a request to
wait for the next outage.

It is therefore **on by default**, bounded rather than unbounded:

| | |
| --- | --- |
| File | `github-api-YYYY-MM-DD.jsonl` in the clone's logs directory (`nightgauge layout path logs`), one segment per UTC day, never committed |
| Bound | Log retention (200 MB and 30 days per log directory) deletes whole old segments; within a day each segment rotates at 5 MB into one numbered backup (`.jsonl.1`) |
| Off switch | `github.api_ledger.enabled: false`, or `NIGHTGAUGE_GITHUB_API_LOG=0` |
| Override | `NIGHTGAUGE_GITHUB_API_LOG=<path>` writes elsewhere; env wins over config in both directions |

**Never sum the pools.** `graphql` and `core` have separate hourly quotas, so
their total is not a budget — and derived cost cannot distinguish another
process spending `core` on the shared token from our own spending. The first
live run of the always-on ledger measured a **70-point GraphQL window and
reported 2216**, almost all of it `core` drift. Every surface that compares
spend against the 5000/hour GraphQL quota (`doctor`, the status-bar meter, the
Action Center card) attributes GraphQL alone; `api-usage --resource graphql`
is how a script asks for the same thing, and it includes `graphql_mutation`
because mutations bill to the same pool. The human report prints an unfiltered
per-resource table instead, which is honest because it labels each pool.

**Never sum parallel buckets.** One process can draw from two buckets of the
same resource — the same identity with different `reset` windows, or two
identities. Cost is the drop in `remaining` within one identity + resource +
reset bucket; a request in a bucket with no prior observation (a new reset or
identity) costs 0, so the gap between two buckets is never booked as spend
(#2692). Each bucket's drain is its high minus low observed `remaining`, which
is correct even for records an older writer priced across buckets. The human
report and `--budget` list one row per bucket (identity, resource, reset,
drain, low, limit, calls) against that bucket's own `limit`, and `--json`
carries them as `buckets`.

**Read the whole SET, not the live file.** The window anyone opens this report
for is the busy one, and a busy hour is the hour that rotates: a reader that
opens only the day's segment reports a sudden collapse in spending at exactly
the moment spending was heaviest. `api-usage` without `--file` reads the set
(`github.LedgerFiles`): a pre-segment `github-api.jsonl` and its backup, if
any, then every dated segment in the window with its backup. A segment log
retention deleted is absent from the set, so a window reaching past it reports
fewer records, never an error. `--file` reads one named file, which is the
archaeology case. An explicit `NIGHTGAUGE_GITHUB_API_LOG=<path>` is written as
named, without dated segments.

Rotation is safe across the several nightgauge processes that share one
workspace ledger. The writer sizes the **path**, not its open handle, so a
process holding an inode a sibling already renamed detects the divergence and
reopens instead of rotating a second time.

#### The two blind spots it used to have (Issue #1913)

Instrumenting the transport records everything that goes THROUGH the transport,
and two large classes of traffic did not. Measured over one workspace's whole
ledger, 77% of the GraphQL points consumed had no nightgauge record within five
seconds of the drop.

- **`gh` subprocesses.** Post-condition gates, recovery actions, non-terminal
  reconcile, survival detection and the deterministic pr-merge stage all shell
  out to `gh`. Every one of those calls spends from the same budget, and none
  of them wrote a record or waited on the headroom gate — so a stage could
  drain the window the next stage needed. They now go through
  `github.RunGhSubprocess`, which pays the shared gate first and then prices
  the call with one free `GET /rate_limit` afterwards. `gh` never prints its
  rate-limit headers, so the resource is inferred from which pool MOVED
  between this process's previous observation and that probe; when nothing
  moved (no baseline yet, or a call that spent nothing) the record's cost is
  zero either way and the subcommand shape picks the pool to baseline.
- **The `serve` daemon's own traffic.** `serve --workspace <root>` threads that
  root through config, the IPC server and the scheduler, but never calls
  `os.Chdir`, and the extension spawned the binary with no `cwd`. The ledger
  resolved `.nightgauge/logs/github-api.jsonl` (its pre-ADR-024 path) against the process working
  directory — the extension host's — which is not a workspace, so the
  greenfield guard opened no file at all. `github.SetAPILedgerWorkspaceRoot`
  makes the explicitly-named workspace authoritative for that path (applied
  from the root command for any `--workspace`/`--workdir` invocation), and the
  extension now spawns the daemon with `cwd` set to the workspace it serves.
  `nightgauge doctor`'s `ledger_daemon_coverage` arm reports the gap if it ever
  reopens: it fires only when a live daemon, with pipeline activity in the same
  window, has zero records under its PID — an idle daemon legitimately spends
  nothing, and an arm that warns during normal quiet is one operators switch
  off.

The extension's project-board writers (`projectFieldWriter`,
`ProjectIterationService`) call the `github.graphqlRaw` IPC method instead of
`gh api graphql`, so their queries run on the daemon's instrumented client.
They fall back to the subprocess when no daemon is connected — a synchronous
board write must not start depending on `serve` being up.

#### Three surfaces read the same window

The file only matters if someone reads it, and the operators who need it most
are the ones who will never run `api-usage`. One hour of the ledger is
therefore surfaced where an operator already looks:

- **`nightgauge doctor` → `github_api_budget`.** Points spent in the last hour,
  the projected hourly rate, and the top three callers. Warns when a window was
  exhausted, or when the projected rate passes **50% of the 5000/hour quota** —
  the point past which one open workspace can exhaust the budget on its own.
  An absent ledger is not a finding: a fresh workspace and a deliberate opt-out
  both legitimately have no file.
- **The VS Code status bar.** The GraphQL item gains the *rate* beside the
  *level* it already showed (`GQL 4,200/5000 3,100/h`), with the top caller in
  the tooltip. Remaining alone was never actionable — it cannot distinguish a
  busy pipeline from a runaway sweep. The reading comes from the Go
  aggregation, not a second TypeScript one, so the two surfaces cannot
  disagree about what was spent.
- **An Action Center `fyi` card** from the doctor producer (ADR-025 § 7):
  the `github_api_budget` warning above, carded with the same threshold, so
  the doctor and the Action Center cannot disagree about one window. The card
  resolves when a later sweep no longer reports it. The check answers from the
  ledger on disk, which is why it can speak while the API is exhausted.

Reading it back, grouped by caller, is what turned #842 from a theory into a
worklist:

```
GitHub API ledger — 25 requests, 84 points billed

By resource:
  graphql                78 pts     15 calls
  core                    6 pts     10 calls

By caller:
      34 pts 40.5%     2 calls  CoverageGap.discoverBoard coveragegap.go:122
      34 pts 40.5%     2 calls  StrandedReadyItems.boardUnreachable strandedready.go:210
      10 pts 11.9%    11 calls  DependabotCoverage.listAlerts dependabotcoverage.go:210
```

Two producers, the same board, one sweep, 81% of the bill — the finding that
`--by caller` makes unmissable and a call-site count cannot show at all.

#### Agent Guidance: A Raw `gh` Board Pull Is Invisible Here (Issue #1428)

The ledger wraps the Go binary's transport. It cannot see a request made by
anything else — and the most expensive GitHub client in this workspace on a
normal day is an **agent session running `gh` in a shell**, which is a separate
process with its own token resolution. A `ProjectV2` board read costs 17 points
per 100-item page (see above); the shared board has ~1,960 items, so

```
gh project item-list 3 --owner nightgauge --limit 3000
  = 20 pages x 17 pts = ~340 GraphQL points, in one command
```

Three such pulls inside a few minutes — an agent iterating on a board-drift
audit — consumes the hourly GraphQL budget outright (#1428). The failure then
surfaces somewhere else entirely: `gh pr checks` starts returning `GraphQL: API
rate limit already exceeded`, because it is **also GraphQL**, so watching CI
during exactly the window a board audit exhausted the quota fails too — and the
natural workaround, polling `gh pr checks` again, spends more of the same pool.
Two rules follow directly from that:

- **Pull the board once, into a file — never iterate against the API.**
  `gh project item-list 3 --owner nightgauge --limit 3000 --format json >
  board.json`, then filter, grep, or script against `board.json`. A second
  question about the same board is a second read of the file, not a second
  `gh project item-list`.
- **Watch CI over REST, not GraphQL.** `gh pr checks` calls GraphQL and shares
  the same 5,000-point pool a board pull just spent. **Do not hand-write the
  raw check-runs endpoint** — a rollup from it can report a required check as
  done by simply omitting it, which reads as GREEN to anything that only
  counts bad conclusions among whatever the response returned (#1540). Use the
  guarded verb instead — the same one `scripts/post-merge-check.sh` delegates
  to post-merge:

  ```bash
  sha=$(gh pr view <PR> --json headRefOid --jq .headRefOid)
  nightgauge ci checks-complete "$sha" --repo {owner}/{repo}
  ```

  The verb reads every page of both GitHub status surfaces — Check Runs and
  legacy Commit Statuses — and counts every context on the SHA, required or
  not: a failed check is RED and a running one is NOT-YET. It resolves required
  contexts from branch protection and rulesets and additionally returns
  NOT-YET when one has not appeared or either surface is unavailable. For a
  merged PR's merge commit (#2055) the PR run is the gate instead: the merge
  commit's tree must equal the PR head's tree, the head's required checks must
  have passed, and whatever else still runs on the merge commit must be
  green, still running being NOT-YET. `cache-warm`, which tests nothing, never
  counts; CodeQL's merge-commit runs are reported as information, because the
  PR's required CodeQL run analysed the same tree (on a tree mismatch they
  count). A tree mismatch with no required check on the merge commit turns
  RED five minutes after the merge; an unreadable required set is never GREEN.
  An empty merge commit waits the same five minutes for push workflows to
  appear, unless the workflows at the merge commit were read and none can run
  on a push to the base branch (#2061); then it is GREEN at once. The script's
  fallback applies a coarser form of that rule: any mention of `push`, or any
  read failure, keeps the wait.
  `ci checks-complete --help` prints `capability: merged-pr-gate`, which the
  script checks before handing off. The post-merge
  hook evaluates a merge commit through the same function.

  Exit codes: `0` GREEN, `1` RED, `2` NOT-YET. Exit `1` means a completed
  check run or commit status failed, and nothing else. An error that prevents
  measuring — token resolution, authentication, a network error, a rate
  limit, a 5xx, an unparseable response, or a bad argument — exits `2` with a
  `could not run: <reason>` line, because it says nothing about the commit.

Before a bulk read, check what it would cost against what is left this hour:
`nightgauge api-usage --budget` reports the remaining GraphQL budget for the
current hour and prices a full board read against it, entirely from the local
ledger — no GitHub request needed to ask the question.

### The Sweep's Board Binding (Issue #844)

The ledger's first finding was not a cadence problem. Two of the three top
callers above were failing outright: the daemon built its sweep forge client as
`BuildRouter("", 0, "")`, whose `0` falls back to `config.Load(os.Getwd())` —
and a daemon's working directory is not a checkout. The project number stayed
0, so every board read came back

```
Could not resolve to a ProjectV2 with the number 0.
```

once per producer per repo per sweep, **billed at the same 17 points as a
successful page**, and `stranded-ready-items` was silently blind for as long as
it was true.

A working directory config would not have fixed it either. A `forge.Router`
binds ONE project number for every repo it answers, so a workspace router
resolves a sibling repo's board number against the primary repo's board. The
router is the wrong granularity for a workspace question.

The daemon now resolves each repo through `config.ResolveRepoProject` — the one
implementation of "which board does repo X use?" (#271/#313) — anchored to the
workspace root it was given rather than to `os.Getwd()`, and caches **one router
per (owner, board)** rather than one per workspace. `forgecmd.BuildRouterAt`
exists for exactly this: `BuildRouter` still reads `os.Getwd()`, which is
correct for a CLI invocation that runs inside the repo it targets and wrong for
every long-lived process.

The sweep reads boards rather than writing to them, so it uses
`ResolveRepoProject` and its reason code, not the filing-policy
`ResolveRepoProjectNumber`: a repo covered by the workspace-wide default board
is swept against it, because that is what a shared-board workspace means. Only
a genuinely **unmapped** repo — nothing declares a board and there is no default
— is refused, and it is refused **before a router is constructed**. That is the
point rather than a detail: the router carries the token and the transport, so
building one is the first step of spending points, and the regression test
asserts on whether it was built at all.

### The Board Snapshot Cache (Issue #845)

A ProjectV2 board read is the most expensive thing this product does: **17
GraphQL points per 100-item page**, against a 5,000-point hourly budget where
almost everything else costs 1. The nested `first:` values in that query were
already tuned 16x down, so the remaining cost is not the query's shape — it is
how many times it is issued.

Measured with the #843 ledger across three repo sweeps, before any cache
existed:

```
71 requests, 184 points billed
  68 pts  4 calls  CoverageGap.discoverBoard          coveragegap.go:122
  68 pts  4 calls  StrandedReadyItems.boardUnreachable strandedready.go:210
```

**136 points — 74% of the entire bill — was two producers asking the same board
the same question inside the same sweep.** Neither knows the other exists, and
neither should have to.

`internal/forge/boardcache` is a read-through cache on `forge.BoardService`, so
producers keep calling `in.Forge.Board().ListOpenItems(ctx)` unchanged:

| Property | Behaviour |
| --- | --- |
| Key | `(owner, project, query)` — **not** repo, so a shared-board workspace reuses one snapshot across repos |
| TTL | 90s default. Short on purpose: the win is collapsing reads milliseconds apart inside one sweep, and a staleness surface must not lie for minutes |
| Concurrency | Concurrent readers of one key share a single fetch — without that, producers running in parallel each miss a cold cache and the duplicate survives |
| Errors | **Never cached.** "I could not look" must not be memoized into "there is nothing there" |
| Age | `Peek` returns the snapshot's `FetchedAt`; a cache that cannot report its own age cannot be audited |
| Invalidation | Any board mutation this process issues drops every cached query for that board — including a mutation that FAILED, since the write may have landed before the error |

After, on the same three sweeps:

```
67 requests, 116 points billed        (184 → 116, a 37% cut)
  68 pts  4 calls  boardcache.(*cachedBoard).ListOpenItems
```

Board reads halved exactly — 8 calls → 4, 136 points → 68 — and the sweep's
verdicts are byte-identical (5 producers evaluated, 0 failed, same cards). In
the **daemon** the saving is larger than this CLI measurement shows: each CLI
invocation is a fresh process and therefore a cold cache, while a daemon holds
one cache across every repo and every sweep inside the TTL.

**`GetItem` is deliberately not cached.** Serving it from a board-wide list
would answer "not on the board" for an item added since the snapshot — the one
answer callers act on destructively.

**Per-status counts are derived from the snapshot, not asked of the forge.**
`CountsByStatus` used to be a forge method — on GitHub a live five-alias
`items(query:"status:… is:open"){totalCount}` document — that the cache
deliberately forwarded, on the theory that deriving counts from the item list
would be a second, divergent aggregation. An audit of the ledger showed the
price of that theory: the VS Code Repositories tree calls `board.counts` once
per repo on every refresh, expand and focus-regain, so on a six-repo shared
board it was the **single largest idle consumer** of the GraphQL budget, and
nothing could collapse the calls because they were not reads of the snapshot.
The snapshot already holds every open item *with* its status. So the forge
method is gone from every adapter, and `boardcache.CountsByStatus(ctx, board)`
is the one aggregation: a loop over `ListOpenItems`, which on a wrapped board
costs zero requests inside the TTL, one 1-point probe after it, and a full
read only when the board moved. The daemon's `board.counts` verb goes through
it via the same `boardServicesFor` accessor as `board.list`. `StatusCounts`
lost its `done` bucket in the same change: Done items are closed and not in
the `is:open` snapshot, and no surface ever read it — the tree wants Ready /
In progress / Backlog, and the dashboard derives its own counts from the item
list it already holds. `TestCountsWithinTTLReadTheSnapshotOnce` pins the
cost claim (red before: two calls, two upstream count queries, zero snapshot
reads).

**Status reads are slices of the open snapshot, and the tree reads it once.**
The Repositories tree needs per-repository Ready / In progress / Backlog counts
with epics excluded (epic grouping is on by default), which a board-wide
`board.counts` cannot give. It used to send `board.list` once per status, so
each repository row cost three `items(query:"status:X is:open")` reads, each
17 points a page, and none of them was shared with `board.counts` or the
sweeps. The `board.listOpen` verb returns the cached `is:open` snapshot itself,
and the extension groups it by status per repository. A board adapter that
implements `boardcache.OpenStatusSubset` promises that its status read is
exactly the open read filtered by status. For such a board, `ListItems` for
any status except Done is answered from a fresh open snapshot with no request.
The GitHub adapter implements it, because its filtered read is the same
document plus `status:"X"`. Done is read without `is:open` and so is excluded.
A status read never starts the larger open read on its own behalf. A caller
that only ever reads one status therefore pays what it paid before, and an
expired open snapshot is not renewed by a status read.

What this saves, and what it does not:

- **Row counts** cost one `board.listOpen` per board per extension cache
  window, shared by every repository on that board. Inside the daemon's TTL
  (`DefaultTTL`, 90 seconds) the answer comes from the snapshot the sweeps
  and `board.counts` already hold.
- **Status drilldowns are not free.** Expanding a status row sends its own
  `board.list` for that status, behind a `github.rateLimit` gate, and the
  extension caches it per status. The daemon answers that request from the
  open snapshot only while the snapshot is fresh. After it expires, the
  request goes through the status entry's own probe and read. A pipeline
  status move expires the extension's per-status entries along with the
  counts, so the next drilldown refetches instead of showing the pre-move
  list.
- **The autonomous scheduler** reads through this cache only for its
  dependency-graph builds (`SetBoardCache` → `depgraph.CachedBoardProvider`,
  which calls `ListOpenItems`). `PickNext`'s Ready read uses its own
  `gh.BoardService` and never touches the cache, because dispatch must not
  act on a snapshot. The scheduler's status moves go through
  `boardcache.WrapProject` (`AutonomousScheduler.projectService`), so each
  move drops that board's snapshots. The post-merge board sync
  (`Scheduler.checkEpicCompletion`, run in the daemon through the embedded
  per-run `Scheduler`) is wrapped the same way; `SetBoardCache` hands the
  cache to both.

`TestStatusReadsAreServedFromAFreshOpenSnapshot` and
`TestBoardListOpen_SharesOneBoardReadWithCountsAndStatusReads` pin the counts;
`TestSchedulerStatusMovesInvalidateSharedBoardCache` pins the scheduler's
writes.

**On github.com the open read is a conditional REST summary.** `board.listOpen`,
`board.counts` and the sweep's board reads use `boardcache.ListOpenSummary`,
which the GitHub adapter serves from REST project items (`q=is:open`) with
relationship COUNTS (`BoardItem.RelationSummary`) instead of lists. It is
cached as its own `open-summary` entry, apart from the list-carrying `open`
entry the dependency graph reads over GraphQL. Every page is revalidated with
its stored ETag, and the store (`internal/github/condstore.go`) is on disk,
keyed by token identity, so an unchanged board costs nothing even right after
a daemon restart; the snapshot cache is keyed by token identity too. The store
lives in `nightgauge/github-conditional` under the OS user cache directory
(`os.UserCacheDir`: `~/Library/Caches` on macOS, `$XDG_CACHE_HOME` or
`~/.cache` on Linux, `%LocalAppData%` on Windows), or in
`$NIGHTGAUGE_CACHE_HOME/github-conditional` when that variable is set — never
inside a repository. Without a user cache directory the daemon keeps it in
memory only. Directories are 0700 and entries 0600; the daemon prunes entries
unwritten for 14 days, and the oldest first past 256 MiB, at start and daily. Status reads (`ListItems(status)`) are REST pages
plus one REST list per non-empty relationship. The change probe reads the
owner's REST project list — one conditional request for every board. GHES, or
a 404 from the REST projects endpoints, uses the GraphQL reads above, and the
summary is then derived from the one `open` snapshot so status reads are still
answered from it. `internal/ipc/github_cost_test.go` prices a window open:
cold, 6 repos cost 4 GraphQL points and 47 counted REST requests, 20 repos 12
points and 150; a re-open after a daemon restart costs 0 and 0.

**Attribution through the cache (#860).** Inserting the cache initially moved
every board read's attribution off the producers and onto `boardcache` — a
silent regression in the one instrument the rest of #842 depends on, since
`--by caller` could no longer answer "which producer is costing me points?" for
the most expensive call in the product.

`ledgerCaller` now skips the cache the same way it already skipped `net/http`,
the GraphQL client and `oauth2`: those layers **forward** a request rather than
originate one, and the field exists to name code an operator can delete or
throttle. Nobody can delete a cache. `isPassThroughFrame` holds that list, with
a table test pinning both directions — the layers that must be skipped, and the
producers and near-miss package names that must never be.

One property to understand when reading the output: with a cache in place, a
board read is attributed to **the producer that missed first** and therefore
caused the fetch; the second producer gets a hit and issues nothing. So
`StrandedReadyItems` owning 68 points does not mean `CoverageGap` is free — it
means `StrandedReadyItems` asked first. Attribution is per *call*, and after
#845 there is only one call to attribute.

#### The daemon reached the cache last (Issue #848)

#845 put the cache under the sweep. The daemon's own board verbs went straight
past it for three more issues, and nothing said so.

Every board verb in `internal/ipc` built its own service inline from an
identity-scoped client:

```go
svc := gh.NewBoardService(c, p.Owner, p.ProjectNumber, gh.ParseOwnerType(p.OwnerType))
return svc.ListItems(ctx, p.Status)
```

So `board.list` read past the snapshot — the tree's `refresh_interval` defaults
to 600s but every other trigger path (activation, view refresh, a run
terminating, a manual refresh) issued a full 17-point board read however warm
the cache was. **This is the Unpinned Wiring class**
(`docs/FAILURE_TAXONOMY.md`): the cache worked, its own tests passed, and no
test could see that production never reached it, because each test supplied the
service itself.

**Wrapping only the reads would have been worse than leaving it alone.** The
cache is correct because mutations drop the snapshot they invalidate, and the
daemon's five mutating verbs each built their own service too. A read-through
cache whose writers bypass the wrapper serves data it already knows to be wrong
— an operator dragging an item to Done would keep seeing it in Ready for up to
the TTL, with nothing red anywhere.

Both halves now come from one accessor, `internal/ipc/board_services.go`:

| | |
| --- | --- |
| `boardServicesFor` | Returns the cached reader and the invalidating writer **as a pair**. Handing out one without the other is the defect, so the accessor does not offer that shape |
| `boardStateFor` | `BoardStateService` used to construct its own `ProjectService`, which put `board.updateStatus` — the most staleness-visible write the daemon makes — outside every wrapper. It now takes the services, so the same interception covers it |
| `TestBoardServicesAreNotBypassed` | A source-level pin: `gh.NewBoardService`, `gh.NewProjectService` and `state.NewBoardStateServiceForClient` may not appear anywhere in `internal/ipc` except the accessor |

The cheaper fix — invalidating at each of the five mutating call sites — was
rejected for the reason the pin exists. It works until someone adds a sixth
verb, and nothing goes red when they do. Interception belongs *under* the call
sites, not in them.

**A project number of 0 invalidates every board, not none.** The blocked-by
verbs are not board-scoped — a dependency edge is not a board concept, so they
construct an unbound service. But `BoardItem` carries `BlockedBy`, so such a
write still changes what a board read returns. `boardcache.WrapProject` treats
an unnameable board as "drop everything": a cold cache costs one refetch, a
confidently wrong one costs an operator acting on a board that has moved.

#### The startup graph build bypassed it too

An audit of a daemon log found the same Unpinned Wiring class one layer up.
Every `nightgauge serve` start — every extension-host reload — called
`RecoverOrphanedRunning`, whose trailing Backlog→Ready promotion scan built the
whole cross-repo dependency graph, and `depgraph.BuildGraph` issued
`gh.NewBoardService(...).ListOpenItems` **per repo on a raw client**. Six repos
on one ~1,900-item shared board was six full reads of the same board at
startup, past both the snapshot cache and the change probe, with autonomous
mode `stopped`.

Two fixes, because two things were wrong:

| | |
| --- | --- |
| `depgraph.BoardProvider` | The builder reads boards through a provider. `BuildGraph` (the CLI) reads straight from the client; the daemon calls `AutonomousScheduler.SetBoardCache` with the server's `BoardCache()` — the one cache the IPC board verbs and the attention sweep's `cachedSweepForgeClientWith` also share — so a graph build inside a sweep's TTL issues nothing. Independently, the builder memoises by `(owner, project)` within one build: N repos on one board is one read even with no cache |
| Lazy at daemon start | `RecoverOrphanedRunning` now runs only the orphan reset while the scheduler is stopped, and logs the deferral. `Run()` — `autonomous.start` — performs the same recovery with the promotion scan, and the first scan cycle builds the graph regardless, so nothing is lost, only moved to when someone asked for it |

`TestBuildGraph_SharedBoardIsReadOnce` and
`TestRecoverOrphanedRunning_StoppedSchedulerReadsNoBoard` pin both; each was
red against the previous tree (3 reads and 1 read respectively, want 1 and 0).

### The Board Change Probe (Issue #847)

The snapshot cache above removes duplicate reads *inside* one window. It does
nothing about the next window: when a snapshot expires, the board is re-read
unconditionally, and on an idle workspace that read almost always discovers
that nothing changed. Sweeps can fire as often as `SweepMinGap` (60s) against a
90s TTL, so an idle hour spends thousands of points learning nothing.

**Whether the read is worth issuing can be answered for one point.**

```graphql
query($owner:String!$projectNumber:Int!){
  organization(login: $owner){ projectV2(number: $projectNumber){ updatedAt } }
}
```

`github.BoardService.ProjectUpdatedAt` — **1 point, measured**, against the
**34** a two-page board read costs on this workspace's main board. It selects no
connection, which is what keeps it at 1; the unit test asserts the *generated*
query contains no `items(`, `first:`, or `nodes`, because the cost claim is the
feature and a fake cannot reject a query that grew a connection.

#### What the probe observes — measured, not assumed

The mechanism this issue originally specified (`/repos/{o}/{r}/events` with
`If-None-Match`) cannot work: the repo event feed carries **no ProjectsV2 events
at all**, so it would report "no movement" with confidence while the board had
moved. A detector must observe the same object the read observes. What
`ProjectV2.updatedAt` actually tracks was then measured against live boards:

| Change | Bumps `updatedAt`? | How it was measured |
| --- | --- | --- |
| Field value (Backlog → Ready) | **Yes** | Disposable board: `16:02:23 → 16:02:43` on a Status write |
| Item added / removed | **Yes** | Same board, add and delete both moved it |
| Linked issue **closed** or reopened | **Yes** | 17 issues closed while Status stayed `Backlog`/`Ready`: every one moved the item, and the project, within 1s of `closedAt` |
| Issue **content** edit — title, labels, body, comments | **No** | A board item whose issue was edited a full **week** after the item's own `updatedAt` last moved |
| Plain reads | **No** | Repeated reads leave it unchanged, so polling the detector cannot make it fire |

The third row is the one worth keeping: closing an issue changes what
`ListOpenItems` returns (it filters `is:open` server-side) *without* anyone
writing a board field, and it was the failure mode most likely to make this
feature wrong. It propagates. The fourth row is the one that survived.

**Do not key the detector on `items.totalCount`.** It is the intuitive signal
and it is the broken one: read immediately after an add it returned `0` on a
one-item board and only settled ~3s later, while `updatedAt` was already fresh
on the first read. A count-based detector would silently miss the very add it
was watching for.

#### The ceiling is the honest name for the blind spot

`BoardItem` carries `Title`, `Labels`, `BlockedBy` and `SubIssues` — all
issue-side fields the probe is structurally blind to. So renewal is **bounded**:

| Constant | Meaning |
| --- | --- |
| `DefaultTTL` (90s) | How long a snapshot stands in without asking anything |
| `MaxRenewedAge` (10m) | Hard ceiling on how long a snapshot may be served on probe evidence, however many times the probe says the board has not moved |

`MaxRenewedAge` is measured from `FetchedAt`, **never** from the last renewal —
measuring it from the renewal would push the ceiling away by one TTL on every
probe so it never binds, which is the silent version of having no ceiling. Past
the ceiling the read is forced and the probe is skipped entirely, since a point
spent on a probe whose answer cannot change the outcome is a wasted point.

`Snapshot` therefore carries two timestamps and they mean different things:
`FetchedAt` is when the DATA was read and stays truthful across renewals;
`VerifiedAt` is when the probe last vouched for it. Freshness counts from the
later of the two; `Age` still reports the age of the data, so a consumer telling
an operator "nothing is stranded" can still say the underlying read is eight
minutes old.

#### Fail open, in every direction

`ChangeProbe` is an **optional** interface, not part of `forge.BoardService`: a
forge with no cheap change signal (GitLab has no ProjectV2 equivalent) should
not implement a method that lies. Every path that is not a confident "the board
did not move" ends in a read — a probe that errors, a probe that is not offered,
an empty or unparseable timestamp, and a board that moved all behave exactly as
they did before #847. The probe can only ever save a read, never suppress one.
A local write still drops the snapshot outright; `invalidatingProject` is
unchanged, and the probe is never asked to second-guess a mutation we issued.

The cost of "optional" is that a signature drift would disable the feature
silently, with nothing failing — the Unpinned Wiring shape in
[FAILURE_TAXONOMY.md](FAILURE_TAXONOMY.md). Two tests pin it:
`TestGitHubBoardServiceImplementsChangeProbe` asserts the real adapter still
satisfies the interface, and `TestWrapReachesForTheProbeCapability` asserts
`Wrap` still reaches for it — the first alone would keep passing if the wiring
were deleted outright.

#### Measured, on the real board

One cache, three reads, ledger on, one TTL boundary crossed:

```
op            cost  status   what
organization     0     200   cold read, page 1  (first call on the resource: no baseline)
organization    17     200   cold read, page 2
                             <- read inside the TTL: no request at all
organization     1     200   past the TTL, board unmoved: the PROBE renewed the snapshot
```

**18 points where three unconditional sweeps would have cost ~102.** The saving
lands in the **daemon**, which holds one cache across sweeps; each CLI
invocation is a fresh process and therefore a cold cache, so `nightgauge
attention sweep` shows the #845 win but never reaches a renewal.

### Doctor — Environment Health Check

The reference for doctor's finding codes, remedies, `--fix`, exit codes and
JSON v2 is [DOCTOR.md](DOCTOR.md); this section keeps the check internals.

```bash
nightgauge doctor [--json]
```

Performs a full pre-flight environment check for pipeline operations. Every
pipeline skill calls this as Phase 0 preflight via `skills/_shared/PREFLIGHT.md`.

**Checks performed**:

| Check key     | What it verifies                                | Required?  |
| ------------- | ----------------------------------------------- | ---------- |
| `binary`      | hook-resolved binary exists; recorded binary agrees when comparable | warning    |
| `gh`          | `gh` CLI reachable via PATH                     | warning    |
| `github_auth` | GitHub token valid and authenticated            | required   |
| `api_user`    | `GET /user` returns non-empty login             | required   |
| `scopes`      | Token has `repo`, `project`, `read:org` scopes  | required   |
| `rate_limit`  | API requests remaining (warn < 500, warn < 100) | warning    |
| `config`      | `.nightgauge/config.yaml` loads; a refused config (for example a plaintext token, #2023) fails here | required\* |
| `project`     | `project_number` and `owner` set in config      | required\* |
| `complexity_model` | this checkout's `complexity-model.yaml` (`nightgauge layout path checkout complexity-model.yaml`) exists; missing output points to `nightgauge outcome init` | warning |
| `tracked_secrets` | No GitHub token or license key in files git tracks under `.nightgauge/` (#2024); each hit is `path:line`, redacted to its prefix, with structured `findings` in `--json`. Files over 1 MiB and binary files are skipped with a note; skipped outside a git work tree | warning |

Plus the leaked-machine-state checks (#330 / #332 / #341), all **warning-only**:

| Check key            | What it verifies                                                    |
| -------------------- | ------------------------------------------------------------------- |
| `worktree_leaks`     | Registered pipeline worktrees older than 24h that `sweep` cannot reclaim, with repo, age, skip reason, and the paths that blocked them |
| `stranded_branches`  | Local branches whose content is already in `origin/<default>` and that **no worktree holds**, per repo — report only, nothing is deleted |
| `pipeline_stashes`   | Stashes carrying the `nightgauge:` marker that were never reclaimed, per repo, with age |
| `orphaned_processes` | Running `nightgauge` processes older than 1h that no live sidecar claims, with PID, age, and argv — plus (#519) any process, regardless of parentage, whose cwd sits inside a pipeline worktree base (the resolved base, the pre-ADR-024 `.nightgauge/worktrees` and `.worktrees`, and `.claude/worktrees`) |

The worktree and stash carriers exist because a 2026-08-04 workspace audit found
**9 leaked worktrees and 5 leaked stashes** — all of them by running `git
worktree list` and `git stash list` by hand in each repo, the oldest five months
old — and `doctor` had reported none of them. Reclamation tooling that cannot
see a leak is indistinguishable from a workspace that has none.

Warning-only by design: a leaked worktree is untidy, not broken, and exiting 2
on a workspace that runs perfectly well teaches operators to stop reading the
output. All three report **unverifiable** rather than healthy when the scan
cannot run — a clean report from a scan that never happened is #296's defect.

A live run's worktree is excluded by **age**, not by the active-worktree set:
`execution.ActiveWorktreeIssues` answers "which issues have a worktree
registered on disk?", which is every worktree this scan can see, so feeding it
back in as `ActiveIssues` (whose contract is "runs in flight") makes every
candidate skip as `active-run` and the check reports nothing, forever.

\* Downgraded to warning for fresh repositories (no `config.yaml`).

A missing complexity model is warning-only because the first Go outcome write
auto-bootstraps it. Running `nightgauge outcome init` explicitly is idempotent:
it creates the canonical SDK-compatible baseline and never replaces an existing
file.

#### Orphaned processes (issue #341)

A killed stage leaks its worktree; a stage that is never killed leaks
**itself**. A `nightgauge autonomous run --dry-run` sat on a workstation for
**31 hours** holding a scheduler slot while every doctor check passed — none of
them enumerated processes, so the leak had no reporter at all.

`orphaned_processes` enumerates `ps -axo pid=,etime=,command=` and classifies
every row whose argv[0] **basename** is `nightgauge`:

| Class    | Rule                                                              | Reported? |
| -------- | ----------------------------------------------------------------- | --------- |
| self     | PID equals this `doctor` process                                  | no        |
| owned    | PID claimed by a sidecar that has made progress within 24h        | no        |
| recent   | unowned, younger than `staleProcessAge` (1h)                      | counted   |
| orphaned | unowned and at least 1h old                                       | **yes**   |

There is no verb-shaped class. `serve` had one until **#388** — see below.

- **argv is evidence, never ownership.** Matching the word `nightgauge`
  anywhere in the command line would claim every `grep`, every editor with a
  nightgauge file open, and the operator's own shell.
- **Ownership is a recent-progress sidecar claim, not a PID's presence.** Every
  long-lived verb writes its OWN pid into the sidecar it owns — the scheduler
  into `autonomous/state.json`, the runner into `current-run.json`, both in
  the checkout's directory (`nightgauge layout path checkout`) — so a presence test is
  self-attestation, and the wedged 31-hour scheduler vouched for itself and
  read as owned forever. A claim counts only while the sidecar's own progress
  timestamp is within `staleSidecarClaim` (24h) of now: `lastScanAt` (rewritten
  every scan cycle), `stage_started_at`, and run-state's `updated_at`, each
  falling back to its start-of-life stamp when the progress field has not been
  written yet. An undated or unparsable claim does not count.
- **The 24h claim window is deliberately not the 1h age floor.** Scan and stage
  cadence is operator-configurable (`autonomous run --interval` may legally
  exceed an hour), so a claim window at the age floor would report healthy,
  idle-but-scheduled schedulers. It mirrors the worktree carrier's
  `staleWorktreeAge` — the same "this machine state has stopped moving"
  threshold — and the incident specimen (31h) still surfaces.
- **Sidecars are read across every repo root _plus the workspace root_.** The
  scheduler's `state.json` is workspace-root-relative, and
  `config.WorkspaceRepoRoots` answers a different question (which repo
  _checkouts_ to scan), so in a multi-repo workspace the scheduler's own
  sidecar sits in a directory that list never contains. A missing or unparsable
  sidecar contributes no PIDs and does **not** undetermine the scan: ownership
  is a narrowing filter, so failing to read one fails toward UNOWNED, which
  fails toward REPORTING — safe only because this carrier never acts. Accepted
  edge: a dead writer's PID recycled by another nightgauge process reads as
  owned while the claim stays fresh.
- **`serve` is claimed like everything else (#388).** The extension host's
  daemon used to be a named argv exception — the one place this carrier let
  argv decide ownership — because it wrote no marker. What that bought was
  invisibility: a daemon that outlived its extension host, the exact
  "everything looks stopped but something is still running" symptom, was
  excepted right alongside the healthy ones. `serve` now writes a claim
  (`pid`, `started_at`, `last_heartbeat_at`, `workspace_root`) through the same
  temp+rename contract as its peers, refreshes it every 15 minutes, and
  releases it on clean shutdown. It is read by the standard progress doctrine
  with no rule of its own; the heartbeat exists because a write-once
  `pid`+`started_at` record would go stale at 24h and report every daemon older
  than a day. On startup a claim naming a dead PID is overwritten silently; one
  naming a different **live** PID logs a WARN naming both (two daemons on one
  workspace) and is taken over, last writer wins. The loser never fights back:
  it re-reads before every heartbeat, stands down when the record names another
  live PID, and its shutdown deletes the record only while that record still
  names its own pid.
- **Serve claims are machine-global: `<STATE>/serve/<key>.json`.** One
  file per workspace, named by a reversible encoding of the workspace root
  ([#1426](#the-serve-registry-issue-1426)), with the root itself inside the
  record as well. Not `.nightgauge/serve.json` in the workspace,
  because this carrier's two halves have different reach: `ps -axo` enumerates
  the **whole machine**, while the sidecar walk visits only the invoking
  workspace's roots. A workspace-local claim is therefore unreadable to a
  doctor run started anywhere else — another workspace on the same box, or a
  sibling repo whose upward walk never reaches the workspace marker — and a
  claim doctor cannot see means a healthy daemon reported as an orphan on every
  run past the 1h floor, which is how a check teaches operators to stop reading
  it. The directory is read unconditionally, and `workspace_root` is what lets
  a **cold** claim be attributed: an orphan line names the workspace whose
  daemon stopped making progress.
- **The heartbeat is host attachment, not liveness (#388).** A bare ticker
  would be a presence test wearing a timestamp — it refreshes for any process
  still alive enough to schedule a goroutine, which is precisely what the
  motivating leak does: `serve` blocks on a stdin whose write end outlives the
  extension host, so an abandoned daemon would vouch for itself forever. So the
  daemon records its parent at claim time and refreshes **only while that is
  still its parent**. The extension host always spawns `serve` as its direct
  child, and an operator running it from a terminal has the shell as parent; in
  both cases losing the parent (macOS and Linux reparent the orphan to
  init/launchd) is the abandoned shape. On the first observed change the daemon
  logs one WARN naming the old and new ppid and stops refreshing permanently —
  the claim then expires within `staleSidecarClaim` and the process is
  reported. A deliberately detached daemon (`nohup … &` from a shell that
  exits) reads the same way, which is intended: nothing supervises it. The
  rejected alternative, an IPC self-ping, is self-attestation wearing a
  protocol — a wedged daemon answers pings, and `doctor` frequently runs with
  no host attached at all. A SIGKILL'd daemon needs no special handling either:
  the abandoned claim stops making progress and expires the same way.
- **The 1h age floor** keeps transient CLI invocations and scan races from
  paging the operator: every verb except `serve` and `autonomous run` finishes
  in minutes, and the incident specimen had been up for 31 hours.
- **Unverifiable rather than healthy** when `ps` is absent (Windows), fails,
  emits a row the parser does not understand, or returns a table that does not
  list `doctor` itself (`ps -ax` always lists its caller, so a self-less table
  did not enumerate this machine). One malformed row undetermines the **whole**
  table — the same rule `execution.ActiveWorktreeIssues` applies to an
  unreadable repo root, and for the same reason: the row that could not be read
  is exactly as likely to be the leak as any other.
- **Report-only.** The check names PIDs and says "verify and terminate
  manually". It never signals a process — a health check that kills on the
  strength of an argv string is a worse failure than the one it fixes.

Accepted limitations, documented rather than papered over:

| Limitation                | Effect                                                                                                                                                            |
| ------------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| **Space in binary path**  | `ps` does not delimit argv[0], so a nightgauge binary installed under a path containing a space reads as a truncated argv[0] and is invisible to the basename test — inherent `ps` ambiguity, not a parser bug |
| **Recycled PID**          | A dead writer's PID reused by another nightgauge process reads as owned until the claim goes stale                                                                 |
| **Wedged but attached `serve`** | A daemon that is alive AND still parented to a live extension host, but internally wedged, keeps refreshing its claim and is never reported. Host attachment is the only progress signal available: the alternatives are a bare ticker (which the abandoned daemon also passes) and an application-level probe, and no such probe exists — an IPC self-ping is self-attestation, and `doctor` frequently runs with no host attached to ask |

The parser is exercised against a **captured, redacted process table** from a
real machine (`internal/doctor/testdata/orphaned-processes/`, captured with the
committed `capture-ps-snapshot.sh`), not an invented one.

##### Foreign cwd holders (issue #519)

The classification above only ever looks for processes the pipeline itself
spawned — it filters to `argv[0]`'s basename being `nightgauge`. But a
pipeline worktree directory is also where **interactive** agent harnesses
(Claude Code, Codex, the VSCode extension) run their own shells, and those
harnesses can leak a detached one: an operator found several `/bin/zsh`
processes still parked with cwd inside `.nightgauge/worktrees/issue-488` (the
pre-ADR-024 worktree base), held
open by a VSCode extension-host background task long after the session ended
and the worktree itself was already removed. None of those shells was ever a
nightgauge process, so the argv-basename filter could never have seen them.

`orphaned_processes` runs a second, cwd-keyed classifier over **every** row
(nightgauge or not, `self` excluded) and folds any hit into the same check:

- **cwd source, one bounded call per platform.** macOS shells
  `lsof -a -d cwd -Fpn -p <comma-joined pids>` **once** for every pid in the
  table (never one `lsof` per process) under a 10s timeout; Linux reads
  `os.Readlink("/proc/<pid>/cwd")` per pid directly, no subprocess, stripping
  the kernel's `" (deleted)"` suffix so a removed directory's path still reads
  plain. A pid this reader cannot resolve (already exited, owned by another
  user) is simply absent from the result — routine on a machine-wide scan —
  but the mechanism itself failing outright (unsupported platform, `lsof`
  produces nothing at all) is a MECHANISM FAILURE, not "nothing found": it
  routes the whole check through `unverifiableProcessScan` rather than
  reporting clean off a scan that never ran (#296).
- **Four known worktree bases per repo root**: the Go `execution.Manager`'s
  resolved base outside the tree (`pipeline.worktree_base`, else
  `STATE/worktrees/<repo-key>`, #2038), `.nightgauge/worktrees` (its pre-#2038
  default), `.worktrees` (the VSCode extension's pre-#2038 default), and
  `.claude/worktrees` (Claude Code's own base).
- **Containment is decided lexically, and cwd need not exist.** Only the
  worktree-base directory (e.g. `STATE/worktrees/<repo-key>`, or the pre-ADR-024
  `<repo>/.nightgauge/worktrees`) is resolved
  with `filepath.EvalSymlinks` — it still exists whenever this scan has
  anything to find, even once the specific worktree subdirectory inside it is
  gone. cwd itself is only `filepath.Clean`ed and made absolute, deliberately
  **not** symlink-resolved: `git worktree remove` deletes the worktree
  directory outright, and `EvalSymlinks` on a path that no longer exists fails
  ENOENT — the exact way the removed-worktree case went undetected before this
  fix. Containment is then `filepath.Rel`, never a string prefix:
  `.../worktrees-old/x` shares the literal prefix `.../worktrees` with
  `.../worktrees/x` but resolves to `../worktrees-old/x`, which is rejected.
- **Stale distinction from `git worktree list --porcelain`**
  (`execution.ActiveWorktreeIssues`, the same parser #110's worktree
  reclamation and `checkLeakedWorktrees` use), called **once per repo root**
  and kept in that shape rather than merged into one workspace-wide
  issue-number set — two repos can each legitimately hold their own
  issue-488, live in one and removed in the other, and merging would let the
  live one paper over the removed one. A holder whose worktree is still
  registered **in its own repo** is tagged `[cwd inside worktree issue-N]`;
  one whose worktree has already been `git worktree remove`d there — the
  shape that can also block a **future** removal — is tagged `[cwd inside
  REMOVED worktree issue-N]` and sorted before the live-worktree holders. A
  `git worktree list` failure in any one repo root undetermines the whole cwd
  half (routed through `unverifiableProcessScan`), the same doctrine as the
  cwd-source mechanism failure above.
- **Live holders are age-gated; REMOVED holders are not.** Every pipeline
  stage and every interactive session legitimately runs with cwd inside a
  LIVE worktree the moment it starts, so a live-worktree holder younger than
  `staleProcessAge` (1h, the same floor #341's own scan uses) is not reported
  — otherwise the check would tell an operator to "verify and terminate"
  work that is simply running. A REMOVED worktree has no legitimate occupant
  at any age, so it is reported immediately regardless — that is the headline
  #519 incident.
- **Report-only, same contract as #341.** The line names PID, elapsed time,
  cwd, and command, then says "verify and terminate manually" — nothing here
  ever signals a process.

**Exit codes**:

| Code | Meaning  | Description                                                |
| ---- | -------- | ---------------------------------------------------------- |
| 0    | Healthy  | All required checks pass, no warnings                      |
| 1    | Degraded | Required checks pass; optional items have warnings         |
| 2    | Broken   | One or more required checks failed; skills halt at Phase 0 |

**JSON output** (`--json`): Schema version `v: 1` — field names are stable after
first merge. Skills parse `healthy`, `exit_code`, `errors[]`, and
`install_instructions`.

```json
{
  "v": 1,
  "healthy": true,
  "exit_code": 0,
  "checks": {
    "binary": { "ok": true, "detail": "/usr/local/bin/nightgauge" },
    "gh": { "ok": true, "detail": "/usr/local/bin/gh" },
    "github_auth": { "ok": true, "detail": "authenticated as octocat" },
    "api_user": { "ok": true, "detail": "octocat" },
    "scopes": { "ok": true, "detail": "repo, project, read:org" },
    "rate_limit": { "ok": true, "detail": "remaining: 4823/5000" },
    "config": { "ok": true, "detail": "configuration loaded" },
    "project": { "ok": true, "detail": "project 42 (owner: nightgauge)" }
  },
  "warnings": [],
  "errors": []
}
```

**Example broken output** (missing GitHub auth):

```json
{
  "v": 1,
  "healthy": false,
  "exit_code": 2,
  "checks": {
    "binary": { "ok": true, "detail": "/usr/local/bin/nightgauge" },
    "gh": { "ok": true, "detail": "/usr/local/bin/gh" },
    "github_auth": {
      "ok": false,
      "error": "GitHub client could not be created — check GITHUB_TOKEN env var or run `gh auth login`"
    },
    "api_user": { "ok": false, "error": "skipped: no authenticated client" },
    "scopes": { "ok": false, "error": "skipped: no authenticated client" },
    "rate_limit": { "ok": false, "error": "skipped: no authenticated client" },
    "config": { "ok": true, "detail": "configuration loaded" },
    "project": { "ok": true, "detail": "project 42 (owner: nightgauge)" }
  },
  "warnings": [],
  "errors": ["GitHub authentication failed — set GITHUB_TOKEN or run `gh auth login`"]
}
```

#### Per-adapter health (`--adapters`)

```bash
nightgauge doctor --adapters codex,claude --json
nightgauge doctor --adapters all          # check every known adapter
```

Adds an `adapters[]` section to the report with deterministic, side-effect-light
facts per execution adapter (Issue #4031). This is **opt-in** — the default
`doctor` run omits the section entirely, so existing skill preflight is
unchanged and fast. An unhealthy adapter is surfaced as a **warning** (exit
code 1), never a required failure: an optional adapter the operator does not use
being uninstalled must not break the environment verdict.

Per adapter the doctor reports:

| Kind   | Adapters                         | `installed` means         | Extra facts                            |
| ------ | -------------------------------- | ------------------------- | -------------------------------------- |
| `cli`  | claude, codex, gemini, copilot   | binary on PATH            | `version`, `version_ok`, `min_version` |
| `sdk`  | claude-sdk, gemini-sdk           | API-key env set           | —                                      |

For `codex`, an `mcp` sub-object reports whether `$CODEX_HOME/config.toml` exists
and whether the nightgauge MCP managed block is present.

Every row can also carry:

| Field      | Meaning                                                                                                          |
| ---------- | ---------------------------------------------------------------------------------------------------------------- |
| `warnings` | Findings that leave the adapter usable but that the operator should act on; each one is also a report warning     |
| `notes`    | Facts a reader of the row needs, such as the directories a run uses; they never change the verdict               |
| `opencode` | The `opencode` row's own section, absent on every other row (below)                                              |

A row's `warnings` degrade the verdict on their own: a row with `ok: true` and
one warning still makes the run exit 1. The `opencode` section reports
`enabled` (whether `NIGHTGAUGE_EXPERIMENTAL_OPENCODE=1` is set), `max_tested`
and `floor_policy` from the compat manifest, `pinned` (whether
`opencode.binary` pins the binary), `last_dispatch_version`, the run's `dirs`,
the `offline` posture, the `endpoints` readiness by endpoint id, and the
`stored_logins` OpenCode holds, by source and never their content. While
`enabled` is `false` no other OpenCode check runs, so `installed: false` on
that row says nothing about whether `opencode` is on `PATH`; the remediation
names the gate. The warnings the `opencode` row reports include a stored
subscription or OAuth login and a context limit clamped to the window a model
server has loaded.

#### CLI catalog drift detection (#551, #604)

`cli`-kind adapters that wire a catalog probe (grok, via `grok models`) get an
extra live-vs-registry comparison: doctor shells the adapter's own catalog
listing and diffs the result against the registry's
`transports.cli.served` facts for that provider (`internal/models`,
`ModelDescriptor.ServedByTransport`). This is the **detection** half of the
#532 class — a registry entry declared CLI-served that the live CLI catalog
does not actually offer — before a run spawns and fails mid-flight.
Enforcement at selection time (fail-closed before spawn) is `CheckTransportServed`
(#579); this probe never blocks a run, it only reports.

The remaining `cli`-kind adapters — `claude`, `codex`, `gemini`, `copilot` —
have **no** catalog probe wired: captured, real evidence (a `--help`
invocation, or the CLI's absence entirely — see
`internal/doctor/testdata/no-catalog-cli-probes/README.md`) showed no
models-listing command to build a parser against, so each declares an
`adapterSpec.catalogSkipReason` instead of `catalogArgs`/`catalogParser`
(#604). This is a deliberate, evidence-backed "no catalog" decision, not an
unfinished one — `checkAdapter` surfaces it via `catalog_warning` (prefixed
`"no catalog probe: "`) once the adapter's own baseline health passes, so the
gap is always explained rather than silently indistinguishable from a probe
nobody got around to wiring. It never affects `ok`.

Only runs on an adapter that is usable (binary present, and its version floor
met or, for claude, one it stays usable below) — a CLI that is not usable
already fails for that reason. Any failure to run or parse the catalog (spawn
error, not authenticated, unrecognized output shape) degrades to
`catalog_warning` and never fails the adapter — only a confirmed drift does:

| Field             | Meaning                                                                            |
| ----------------- | ----------------------------------------------------------------------------------- |
| `catalog`         | present when the probe ran and parsed; `provider`, `transport`, `live` (catalog ids), `default` (CLI's own reported default), `missing` (registry `served:true` absent from `live` — fails the adapter), `undeclared` (`live` ids the registry does not mark `served:true` — warning only, the inverse of #532) |
| `catalog_warning` | set when the probe was skipped/degraded (spawn error, unparseable output), or to report `undeclared` drift; never on its own evidence for `ok:false` |

```json
{
  "adapter": "grok",
  "kind": "cli",
  "binary": "grok",
  "installed": true,
  "version": "1.0.4",
  "version_ok": true,
  "catalog": {
    "provider": "xai",
    "transport": "cli",
    "live": ["grok-4.6", "grok-4.5"],
    "default": "grok-4.6"
  },
  "ok": true
}
```

A `missing` entry looks like:

```json
{
  "catalog": { "provider": "xai", "transport": "cli", "live": ["grok-4.6"], "missing": ["grok-4.5"] },
  "ok": false,
  "remediation": "provider xai model(s) grok-4.5 are declared transports.cli.served=true in the registry, but `grok models` does not list them — confirm with `grok models`, then correct the registry's transports.cli.served fact if the CLI catalog changed (the #532 class)."
}
```

Auth status (`codex login status`, `claude auth status`, …) is intentionally
**not** probed here — it lives in the SDK adapters' auth preflight
(`runAdapterAuthPreflight`), which runs before a dispatch. The findings these
rows produce are documented in [DOCTOR.md](DOCTOR.md#adapter-health-in-detail).

Each CLI adapter's `min_version` floor and its floor policy come from its
compat manifest, `internal/adaptercompat/manifests/<adapter>.json`, which also
records the newest tested version, the upstream release feeds, the install
recipe and the captured fixtures. OpenCode's per-run config is checked at
dispatch instead: every document is decoded back into the native 2.x type
with unknown keys refused (`validateOpenCodeConfigDocument`) before OpenCode
receives it.
A Go test holds the doctor to the manifest.
Its `required_flags` are exactly the flags the adapter's `BuildCommand` emits,
and the flag-contract tests (`internal/execution/adapters/flag_contract_test.go`)
check each of them against the CLI's own `--help`, captured at the newest
tested version by `scripts/capture-cli-help.sh` — for `claude-headless`,
`codex`, `grok` and `opencode`. `gemini` and `copilot` have no capture
(neither CLI is installed on the maintainer's machine, `helpNotCaptured` in
the test); their `required_flags` is still held equal to what `BuildCommand`
emits, but not against either CLI's real `--help`.
The script runs each install and `--help` in a process group of its own and,
after it exits or times out, kills that group and every descendant its 0.2s
poll saw, including one that called `setsid()`; it re-identifies each by pid
and start time first, so a recycled pid is never signalled. A daemon that
double-forks within one poll interval is never seen and can outlive the call.
A CLI below its floor gets `version_ok: false` and a remediation naming the
floor. Codex, gemini and grok also get `ok: false`. Claude's floor
is the oldest version a captured fixture backs, not a known break, so a claude
below it keeps `ok: true`, gets a `⚠` row and adds no warning; it still gets
the model probe. That holds only under the `warn` policy: under `fail_closed`,
any CLI below its floor gets `ok: false`. If the embedded manifests fail to
load, a failing `compat-manifests` row leads the section and names the
manifest and field.

```json
{
  "v": 1,
  "healthy": true,
  "exit_code": 1,
  "checks": { "...": "..." },
  "warnings": ["adapter \"codex\" not ready: Install the codex CLI and ensure it is on PATH."],
  "errors": [],
  "adapters": [
    {
      "adapter": "codex",
      "kind": "cli",
      "binary": "codex",
      "installed": false,
      "version_ok": false,
      "min_version": "0.111.0",
      "mcp": {
        "config_path": "/Users/me/.codex/config.toml",
        "config_present": true,
        "managed_block": true
      },
      "ok": false,
      "remediation": "Install the codex CLI and ensure it is on PATH."
    },
    {
      "adapter": "claude",
      "kind": "cli",
      "binary": "claude",
      "installed": true,
      "path": "/usr/local/bin/claude",
      "version": "2.1.179",
      "version_ok": true,
      "ok": true
    }
  ]
}
```

### Scan — Dependency Audit

```bash
nightgauge scan deps [--workdir DIR] [--ecosystems nodejs,python,go,rust] [--include-vulns=true|false] [--json]
```

Runs per-ecosystem vulnerability and outdated-package scans by shelling out to
`npm`, `pip-audit`/`pip`, `govulncheck`/`go list`, and `cargo audit`/`cargo
outdated`. Replaces the bash + jq audit chain duplicated across `health-check`,
`security-audit`, and `dep-modernize` (audit row **B3**).

The verb is **non-fatal by design** — when an ecosystem's tooling is not on
PATH, the scan records `available: false` and an entry in `errors[]` instead
of failing. `npm audit` exits non-zero when vulnerabilities are found; that
exit code is treated as informational, not an error.

**Auto-detection** picks an ecosystem when its lockfile/manifest is present in
`--workdir`:

| Ecosystem | Detection files                                  | Audit tool    | Outdated tool    |
| --------- | ------------------------------------------------ | ------------- | ---------------- |
| nodejs    | `package.json`                                   | `npm audit`   | `npm outdated`   |
| python    | `requirements.txt`, `pyproject.toml`, `setup.py` | `pip-audit`   | `pip list`       |
| go        | `go.mod`                                         | `govulncheck` | `go list -m -u`  |
| rust      | `Cargo.toml`                                     | `cargo audit` | `cargo outdated` |

**Flags**:

| Flag                   | Default | Behavior                                                                            |
| ---------------------- | ------- | ----------------------------------------------------------------------------------- |
| `--workdir DIR`        | cwd     | Directory to scan.                                                                  |
| `--ecosystems LIST`    | _all_   | Comma-separated subset. Unknown values exit 2.                                      |
| `--include-vulns=BOOL` | `true`  | Skip the audit (vuln) step when false; outdated step still runs. Useful in slow CI. |
| `--json`               | `false` | Emit JSON instead of human-readable output. Skills always set this.                 |

**Exit codes**:

| Code | Meaning                                                             |
| ---- | ------------------------------------------------------------------- |
| 0    | Scan completed (vulnerabilities may be present — counts, not gates) |
| 1    | Every detected ecosystem reported unavailable tooling (warning)     |
| 2    | Hard error (e.g. invalid `--ecosystems` value, internal failure)    |

**JSON output** (`--json`): Schema version `v: 1` — field names are stable
after first merge. All four ecosystems always appear in `ecosystems` even when
undetected, so skills can pin to fixed jq paths. `vulnerabilities` is `null`
when the audit step did not run (tool absent, `--include-vulns=false`, or
ecosystem not detected).

```json
{
  "v": 1,
  "workdir": "/abs/path/scanned",
  "ecosystems": {
    "nodejs": {
      "detected": true,
      "available": true,
      "vulnerabilities": { "critical": 0, "high": 1, "moderate": 3, "low": 0 },
      "outdated": 12,
      "errors": []
    },
    "python": {
      "detected": true,
      "available": false,
      "vulnerabilities": null,
      "outdated": 0,
      "errors": ["pip-audit not on PATH"]
    },
    "go": {
      "detected": false,
      "available": false,
      "vulnerabilities": null,
      "outdated": 0,
      "errors": []
    },
    "rust": {
      "detected": false,
      "available": false,
      "vulnerabilities": null,
      "outdated": 0,
      "errors": []
    }
  },
  "totals": { "critical": 0, "high": 1, "moderate": 3, "low": 0, "outdated": 12 },
  "warnings": []
}
```

**Severity mapping**: severities below moderate (info, none) and unknown values
fold into `low` to keep the schema closed. Tools that don't expose a per-vuln
severity (currently `pip-audit` and `govulncheck`) fold every finding into
`moderate` and `high` respectively — a safe default that errs toward visible
counts. Skills that need precise severity should not consume those buckets.

**Examples**:

```bash
# Full scan — all detected ecosystems with vulns + outdated
nightgauge scan deps --json

# Outdated-only sweep (skip slow audit calls in CI)
nightgauge scan deps --include-vulns=false --json

# Narrow to two ecosystems
nightgauge scan deps --ecosystems nodejs,python --json

# Pipe directly to jq path
nightgauge scan deps --json | jq '.totals'
```

### Scan — Ecosystem Detection

```bash
nightgauge scan ecosystem [--workdir DIR] [--json]
```

Detects which language ecosystems (nodejs, python, go, rust, java) are present
in `--workdir` and whether the project is a monorepo (npm/yarn/pnpm
workspaces, Cargo workspace, `go.work`). Replaces the bash + jq file-existence
chain duplicated across `health-check`, `security-audit`, `refactor-rewrite`,
and `dep-modernize` Phase 0 (audit row **B1**).

The verb is **non-fatal by design** — malformed manifests and unparseable
workspace declarations are recorded in `warnings[]` rather than causing the
scan to fail. Detection is pure file existence + tiny TOML/JSON parsing; no
subprocess, no network.

**Detection rules**:

| Ecosystem | Manifest files                                   | Lockfile (first match wins)                                                            |
| --------- | ------------------------------------------------ | -------------------------------------------------------------------------------------- |
| nodejs    | `package.json`                                   | `package-lock.json`, `npm-shrinkwrap.json`, `yarn.lock`, `pnpm-lock.yaml`, `bun.lockb` |
| python    | `pyproject.toml`, `setup.py`, `requirements.txt` | `poetry.lock`, `Pipfile.lock`, `uv.lock`, `requirements.txt`                           |
| go        | `go.mod`                                         | `go.sum`                                                                               |
| rust      | `Cargo.toml`                                     | `Cargo.lock`                                                                           |
| java      | `pom.xml`, `build.gradle`, `build.gradle.kts`    | _none_ (Maven and Gradle have no canonical single lockfile by default)                 |

**Monorepo discriminators**:

| `monorepo_kind`     | Trigger                                                     |
| ------------------- | ----------------------------------------------------------- |
| `nodejs-workspaces` | `package.json` has top-level `workspaces` (array or object) |
| `cargo-workspace`   | `Cargo.toml` has a `[workspace] members = [...]` table      |
| `go-workspace`      | `go.work` exists with `use ( ./… )` directives              |
| `mixed`             | More than one of the above markers present                  |
| `""`                | None of the above (`is_monorepo=false`)                     |

**Flags**:

| Flag            | Default | Behavior                                                            |
| --------------- | ------- | ------------------------------------------------------------------- |
| `--workdir DIR` | cwd     | Directory to scan.                                                  |
| `--json`        | `false` | Emit JSON instead of human-readable output. Skills always set this. |

**Exit codes**:

| Code | Meaning                                                  |
| ---- | -------------------------------------------------------- |
| 0    | Scan completed                                           |
| 2    | Hard error (e.g. unresolvable workdir, internal failure) |

**JSON output** (`--json`): Schema version `v: 1` — field names are stable
after first merge. `lockfiles` is always populated for all five ecosystems
even when undetected, so skills can pin to fixed jq paths. `lockfile`
(singular) is the lockfile of the first alphabetically detected ecosystem,
provided as a convenience for single-ecosystem repos.

```json
{
  "v": 1,
  "workdir": "/abs/path/scanned",
  "ecosystems": ["go", "nodejs"],
  "is_monorepo": true,
  "monorepo_kind": "nodejs-workspaces",
  "packages": ["packages/foo", "packages/bar"],
  "lockfile": "go.sum",
  "lockfiles": {
    "nodejs": "package-lock.json",
    "python": "",
    "go": "go.sum",
    "rust": "",
    "java": ""
  },
  "warnings": []
}
```

**Examples**:

```bash
# Detect ecosystems + monorepo kind in current directory
nightgauge scan ecosystem --json

# Pipe directly to jq paths
nightgauge scan ecosystem --json | jq '.ecosystems'
nightgauge scan ecosystem --json | jq -r '.monorepo_kind'

# Read into shell arrays for downstream phases
ECO_JSON=$(nightgauge scan ecosystem --json --workdir "$ASSESS_PATH")
ECOSYSTEMS=( $(echo "$ECO_JSON" | jq -r '.ecosystems[]') )
IS_MONOREPO=$(echo "$ECO_JSON" | jq -r '.is_monorepo')
PACKAGES=( $(echo "$ECO_JSON" | jq -r '.packages[]') )
```

### Scan — Secret Pattern Detection

```bash
nightgauge scan secrets [--workdir DIR] [--json]
```

Scans `--workdir` for the six fixed secret patterns codified in the
`security-audit` skill — generic key/value secrets, PEM private key headers,
AWS access keys, JWT/bearer tokens, embedded connection strings, and committed
`.env` files. Replaces the inline `grep -rn ... | wc -l` chains in
`security-audit` Phase 2.2 (audit row **B41**).

The verb is **non-fatal by design** — unreadable files and oversize-skips are
recorded in `warnings[]` rather than causing the scan to fail. Detection is
pure regex over file content; no subprocess, no network. Counts are
**line-based** (each pattern increments at most once per matching line,
mirroring `grep -rn ... | wc -l` behavior) so scoring rubrics calibrated
against the prior implementation remain valid.

**Patterns**:

| `patterns` key      | What it detects                                                                                       | Example regex (excerpt)                                   |
| ------------------- | ----------------------------------------------------------------------------------------------------- | --------------------------------------------------------- |
| `generic_kv`        | Quoted assignments to `api_key`, `password`, `token`, `auth_token`, `access_key`, `private_key`, etc. | `(api[_-]?key\|secret\|password\|...)\s*[:=]\s*['"]…['"]` |
| `pem_private_key`   | PEM private-key headers (RSA / EC / DSA / OPENSSH).                                                   | `BEGIN (RSA \|EC \|DSA \|OPENSSH )?PRIVATE KEY`           |
| `aws_access_key`    | AWS access key IDs (`AKIA…`).                                                                         | `AKIA[0-9A-Z]{16}`                                        |
| `jwt_bearer`        | Long quoted strings assigned to `jwt_secret` or `bearer`.                                             | `(jwt[_-]?secret\|bearer)\s*[:=]\s*['"]…['"]`             |
| `connection_string` | DB URLs with embedded credentials (mysql, postgres, mongodb, redis, amqp).                            | `(mysql\|postgres\|...)://[^:@\s]+:[^@\s]+@`              |
| `dotenv_files`      | Bare `.env` files (`.env.example` / `.env.sample` / `.env.template` excluded).                        | _path-based_                                              |

False-positive filters mirror the SKILL.md exactly: a broad
case-insensitive filter (`example|placeholder|your[_-]?|<|>|REPLACE|TODO|test|mock|fake|dummy`)
suppresses `generic_kv` and `jwt_bearer` matches; a narrower case-sensitive
filter (`example|localhost|127.0.0.1|REPLACE|TODO`) suppresses
`connection_string` matches. The `pem_private_key` and `aws_access_key`
passes have no FP filter — those tokens are treated as hard signals
regardless of surrounding text.

Per-pattern file-extension allowlists also mirror the SKILL.md `--include`
lists. The `aws_access_key` pass intentionally has no allowlist (every file
is in scope) because the original `grep -rn` invocation omitted `--include`.

Excluded directories (pruned at walk time): `.git`, `node_modules`, `vendor`,
`dist`, `build`, `coverage`. Files larger than 5 MiB are skipped with a
warning.

**Flags**:

| Flag            | Default | Behavior                                                            |
| --------------- | ------- | ------------------------------------------------------------------- |
| `--workdir DIR` | cwd     | Directory to scan.                                                  |
| `--json`        | `false` | Emit JSON instead of human-readable output. Skills always set this. |

**Exit codes**:

| Code | Meaning                                                     |
| ---- | ----------------------------------------------------------- |
| 0    | Scan completed (matches may be present — counts, not gates) |
| 2    | Hard error (e.g. unresolvable workdir, internal failure)    |

**JSON output** (`--json`): Schema version `v: 1` — field names are stable
after first merge. `patterns` is always populated for all six pattern keys
even when zero matches were found, so skills can pin to fixed jq paths
without null-handling.

```json
{
  "v": 1,
  "workdir": "/abs/path/scanned",
  "patterns": {
    "generic_kv": 3,
    "pem_private_key": 0,
    "aws_access_key": 1,
    "jwt_bearer": 0,
    "connection_string": 0,
    "dotenv_files": 0
  },
  "total": 4,
  "warnings": []
}
```

**Examples**:

```bash
# Scan current directory and pipe to jq
nightgauge scan secrets --json | jq '.patterns'

# Read into shell variables for downstream scoring
SECRETS_JSON=$(nightgauge scan secrets --workdir "$ASSESS_PATH" --json)
SECRET_GENERIC=$(echo "$SECRETS_JSON" | jq -r '.patterns.generic_kv')
SECRET_TOTAL=$(echo "$SECRETS_JSON" | jq -r '.total')
```

### Scan — Changed-File Secret Patterns (gating)

```bash
nightgauge scan diff-secrets --base <ref> [--workdir DIR] [--json]
```

Scans the files in `git diff --name-only <base>...HEAD` for the four critical
and five warning patterns that pr-create Step 2.5.3 calls it for. Paths under
`.nightgauge/` or `dist/`, or inside any `node_modules/`, are skipped, as are deleted and
binary files. Contents are read from the HEAD commit, never the working tree,
so `head_sha` names exactly what was scanned. Patterns are case-insensitive. A
hit is dropped when its line content matches the false-positive filter; the
path is not consulted, so an exclude word such as `test` or `mock` in the path
does not hide a hit. Counts are matching lines
per pattern. Output is deterministic and never contains file content; each
finding carries at most five sample line numbers. The orchestrator can re-run
the verb after a fix without rendering the skill.

Schema version 1: `v`, `base`, `head_sha`, `files_scanned`, `critical`,
`warnings`, `files[]` (`path`, `critical`, `warnings`,
`findings[]` of `severity`, `pattern`, `count`, `lines`).

Exit codes: `0` no critical finding, `1` one or more critical findings (JSON
still printed), `2` hard error (not a repository, base ref does not resolve).

**Divergence from `scan secrets`:** changed files only, a different pattern set
with a critical/warning split, and a gating exit code. `scan secrets` stays
the audit-rubric counter.

### Scan — Debt Markers (TODO/FIXME/HACK/XXX)

```bash
nightgauge scan debt [--workdir DIR] [--json]
```

Walks `--workdir` counting `TODO`, `FIXME`, `HACK`, `XXX` comment markers in
files matching the source-extension allowlist (`.ts`, `.tsx`, `.js`, `.jsx`,
`.py`, `.go`, `.rs`, `.java`, `.kt`). Replaces the inline `grep -cE 'TODO|FIXME|HACK|XXX' | awk`
chain in `health-check` Phase 3.1 and the equivalent pass in `refactor-rewrite`
Phase 2.2 (audit row **B5**). This PR migrates `health-check` Phase 3.1 as the
proof consumer; the `refactor-rewrite` migration is deferred under the same
B5 banner.

The verb is **non-fatal by design** — oversize files (>5 MiB) and unreadable
files surface as `warnings[]` entries rather than errors. Counts are
**line-based**: each marker increments at most once per matching line,
mirroring `grep -cE 'TODO|FIXME|HACK|XXX' file | awk '{sum+=$NF}'` behavior so
existing scoring rubrics (e.g. `<5 markers → 90-100 quality`,
`>100 markers → 0-29`) remain calibrated.

Word boundaries are enforced (`\bTODO\b`) so `TODOIST` does NOT match `TODO`.
The original `grep -cE` does not enforce boundaries; rubric tolerances are
wide enough that the slight tightening keeps scoring calibrated. `Files`
counts the number of source files containing at least one marker line —
useful when the rubric weights "spread across many files" differently than
"concentrated in one".

Excluded directories (pruned at walk time): `.git`, `node_modules`, `vendor`,
`dist`, `build`, `coverage`.

**Flags**:

| Flag            | Default | Behavior                                                            |
| --------------- | ------- | ------------------------------------------------------------------- |
| `--workdir DIR` | cwd     | Directory to scan.                                                  |
| `--json`        | `false` | Emit JSON instead of human-readable output. Skills always set this. |

**Exit codes**:

| Code | Meaning                                                  |
| ---- | -------------------------------------------------------- |
| 0    | Scan completed                                           |
| 2    | Hard error (e.g. unresolvable workdir, internal failure) |

**JSON output** (`--json`): Schema version `v: 1` — field names and marker
keys are stable after first merge. `markers` is a fixed-shape object so all
four marker keys plus `total` are always present.

```json
{
  "v": 1,
  "workdir": "/abs/path/scanned",
  "markers": {
    "todo": 109,
    "fixme": 20,
    "hack": 12,
    "xxx": 14,
    "total": 155
  },
  "files": 15,
  "warnings": []
}
```

**Examples**:

```bash
# Total marker count via jq
nightgauge scan debt --json | jq -r '.markers.total'

# Read into shell variables for the health-check rubric
DEBT_JSON=$(nightgauge scan debt --workdir "$ASSESS_PATH" --json)
DEBT_TOTAL=$(echo "$DEBT_JSON" | jq -r '.markers.total')
DEBT_FILES=$(echo "$DEBT_JSON" | jq -r '.files')
```

### Scan — Test/Source Ratio

```bash
nightgauge scan tests [--workdir DIR] [--json]
```

Walks `--workdir` counting test files (basenames matching `*.test.*`,
`*.spec.*`, `*_test.*`, `test_*`) versus source files (same extension
allowlist as `scan debt`, minus test files). Pure path classification — no
file content is read. Replaces the parallel-Glob test/source counting in
`health-check` Phase 2.2 and the equivalent inline pass in `refactor-rewrite`
Phase 2.1 (audit row **B5**).

The ratio is `float64`, set to `0` when `source_files == 0` (explicit
zero-source guard, not NaN). A file matching a test pattern is NEVER also
counted as a source file.

Excluded directories (pruned at walk time): `.git`, `node_modules`, `vendor`,
`dist`, `build`, `coverage`.

**Flags**:

| Flag            | Default | Behavior                                                            |
| --------------- | ------- | ------------------------------------------------------------------- |
| `--workdir DIR` | cwd     | Directory to scan.                                                  |
| `--json`        | `false` | Emit JSON instead of human-readable output. Skills always set this. |

**Exit codes**:

| Code | Meaning                                                  |
| ---- | -------------------------------------------------------- |
| 0    | Scan completed                                           |
| 2    | Hard error (e.g. unresolvable workdir, internal failure) |

**JSON output** (`--json`): Schema version `v: 1` — field names are stable
after first merge.

```json
{
  "v": 1,
  "workdir": "/abs/path/scanned",
  "source_files": 750,
  "test_files": 757,
  "test_to_source_ratio": 1.0093333333333334,
  "warnings": []
}
```

**Examples**:

```bash
# Three-line read for the health-check rubric
TESTS_JSON=$(nightgauge scan tests --workdir "$ASSESS_PATH" --json)
TEST_FILE_COUNT=$(echo "$TESTS_JSON" | jq -r '.test_files')
SOURCE_FILE_COUNT=$(echo "$TESTS_JSON" | jq -r '.source_files')
TEST_RATIO=$(echo "$TESTS_JSON" | jq -r '.test_to_source_ratio')
```

### Test — Inventory and Risk Scoring

Two deterministic verbs absorb the inline Glob + grep + git log shell from
`skills/nightgauge-test-scaffold/SKILL.md` Phases 1 (Steps 1.1–1.4) and
Phase 3 (Steps 3.1–3.5). Implements audit row **B39**.

The scoring tables (criticality boosts, branching/commits/importer buckets,
priority thresholds) reproduce the SKILL.md prose verbatim — they are part
of the v1 contract. Both verbs share the source-extension allowlist and
excluded-dir set used by `scan tests`: extensions `.ts`, `.tsx`, `.js`,
`.jsx`, `.py`, `.go`, `.rs`, `.java`, `.kt`; pruned dirs `.git`,
`node_modules`, `vendor`, `dist`, `build`, `coverage`.

#### `test inventory`

```bash
nightgauge test inventory [--workdir DIR] [--json]
```

Walks `--workdir`, classifies each file as source or test (basename
patterns `*.test.*`, `*.spec.*`, `*_test.*`, `test_*`), derives the
test→source mapping by stripping the test suffix, and lists source files
with no matching test. Pure path classification — no file content is read.
Paths in the result are workdir-relative with POSIX-style separators so
the output can pipe directly into `test risk-score --files`.

**Flags**:

| Flag            | Default | Behavior                                                            |
| --------------- | ------- | ------------------------------------------------------------------- |
| `--workdir DIR` | cwd     | Directory to scan.                                                  |
| `--json`        | `false` | Emit JSON instead of human-readable output. Skills always set this. |

**Exit codes**:

| Code | Meaning                                                  |
| ---- | -------------------------------------------------------- |
| 0    | Inventory completed                                      |
| 2    | Hard error (e.g. unresolvable workdir, internal failure) |

**JSON output** (`--json`): Schema version `v: 1` — field names are stable
after first merge.

```json
{
  "v": 1,
  "workdir": "/abs/path/scanned",
  "counts": {
    "source_files": 750,
    "test_files": 312,
    "untested_files": 438
  },
  "source_files": ["src/a.ts", "src/b.ts"],
  "test_files": ["src/a.test.ts"],
  "test_to_source_mapping": { "src/a.test.ts": "src/a.ts" },
  "untested_files": ["src/b.ts"],
  "warnings": []
}
```

#### `test risk-score`

```bash
nightgauge test risk-score (--files PATH | --stdin) [--workdir DIR] [--json]
```

Scores each input file by combining four sub-scores:

- **business_criticality** — case-insensitive substring match against the
  Phase 3.1 priority order (payment/billing/checkout `+40`, auth/session
  `+35`, router/handler/controller `+25`, middleware/interceptor `+20`,
  service/repository `+15`, util/helper `+5`). First match wins.
- **complexity** — count of branching keywords (`if`, `else`, `switch`,
  `case`, `for`, `while`, `try`, `catch`, `&&`, `||`); bucketed `0–5 →
  +5`, `6–15 → +15`, `16–30 → +25`, `31+ → +35`.
- **change_frequency** — `git -C <workdir> log --since="6 months ago"`
  line count for the file; bucketed `0–2 → +0`, `3–5 → +10`, `6–15 →
  +20`, `16+ → +30`. Non-git workdirs return `0` and emit a single
  deduped warning.
- **dependency_depth** — count of files within the source allowlist that
  contain the file's basename-stem as a substring (excluding the file
  itself); bucketed `0–1 → +0`, `2–5 → +10`, `6–10 → +20`, `11+ → +30`.
  This is an approximation, NOT an import-graph traversal.

Composite is `min(100, sum)`; priority is `critical` (80–100), `high`
(60–79), `medium` (40–59), `low` (0–39). Entries are sorted by score
descending, then by file path ascending, for stable ordering.

**Input**: `--files PATH` reads newline-delimited paths from a file
(blank lines and lines starting with `#` are ignored). `--stdin` reads
the same format from standard input. Paths may be absolute or
workdir-relative.

**Flags**:

| Flag            | Default | Behavior                                                                  |
| --------------- | ------- | ------------------------------------------------------------------------- |
| `--files PATH`  | —       | Path to a newline-delimited file list (mutually exclusive with `--stdin`) |
| `--stdin`       | `false` | Read newline-delimited file list from stdin                               |
| `--workdir DIR` | cwd     | Project root for `git log` + importer scans.                              |
| `--json`        | `false` | Emit JSON instead of human-readable output. Skills always set this.       |

**Exit codes**:

| Code | Meaning                                          |
| ---- | ------------------------------------------------ |
| 0    | Scoring completed                                |
| 2    | Hard error (bad flag, input read error)          |

**JSON output** (`--json`): Schema version `v: 1` — field names are stable.

```json
{
  "v": 1,
  "workdir": "/abs/path/scanned",
  "entries": [
    {
      "file": "src/checkout.ts",
      "business_criticality": 40,
      "complexity": 25,
      "change_frequency": 20,
      "dependency_depth": 10,
      "score": 95,
      "priority": "critical"
    }
  ],
  "warnings": []
}
```

**Examples**:

```bash
# Pipe inventory's untested list straight into risk-score
nightgauge test inventory --workdir . --json | \
  jq -r '.untested_files[]' > /tmp/untested.txt
nightgauge test risk-score --files /tmp/untested.txt --workdir . --json | \
  jq '.entries[0:5]'

# Or via stdin
nightgauge test inventory --json | jq -r '.untested_files[]' | \
  nightgauge test risk-score --stdin --json | \
  jq -r '.entries[] | select(.priority=="critical") | .file'
```

### Scan — Linter / Formatter Tooling

```bash
nightgauge scan tooling [--workdir DIR] [--json]
```

Stat-probes `--workdir` for canonical linter and formatter config files at
the repo root. Linters: `eslint`, `ruff`, `golangci`, `clippy`, `flake8`,
`pylint`, `checkstyle`. Formatters: `prettier`, `editorconfig`, `black`,
`ruff_format`. Additionally, when `pyproject.toml` exists at root, the verb
detects `[tool.ruff]` / `[tool.black]` / `[tool.ruff.format]` sections via
anchored multiline regex (line-start match against TOML section headers).

Replaces the linter/formatter probe chains in `health-check` Phase 3.2 and
the equivalent inline pass in `refactor-rewrite` Phase 2.2 (audit row
**B5**).

Detection rules mirror the SKILL.md sources exactly — no new linters or
formatters are added in this verb. Probes are O(linterCount +
formatterCount) `os.Stat` calls plus one bounded `pyproject.toml` read
(capped at 1 MiB). No directory walk.

All keys in `linters` / `formatters` are pre-populated with `false` so
consumer jq paths never resolve to null. The convenience booleans
`linter_present` / `formatter_present` are `true` when ANY corresponding
key is `true`.

**Flags**:

| Flag            | Default | Behavior                                                            |
| --------------- | ------- | ------------------------------------------------------------------- |
| `--workdir DIR` | cwd     | Directory to probe.                                                 |
| `--json`        | `false` | Emit JSON instead of human-readable output. Skills always set this. |

**Exit codes**:

| Code | Meaning                                                  |
| ---- | -------------------------------------------------------- |
| 0    | Scan completed                                           |
| 2    | Hard error (e.g. unresolvable workdir, internal failure) |

**JSON output** (`--json`): Schema version `v: 1` — field names and the
linter / formatter keys are stable after first merge.

```json
{
  "v": 1,
  "workdir": "/abs/path/scanned",
  "linters": {
    "eslint": true,
    "ruff": false,
    "golangci": false,
    "clippy": false,
    "flake8": false,
    "pylint": false,
    "checkstyle": false
  },
  "formatters": {
    "prettier": true,
    "editorconfig": true,
    "black": false,
    "ruff_format": false
  },
  "linter_present": true,
  "formatter_present": true,
  "warnings": []
}
```

**Examples**:

```bash
# Boolean check for the health-check rubric
TOOLING_JSON=$(nightgauge scan tooling --workdir "$ASSESS_PATH" --json)
LINTER_PRESENT=$(echo "$TOOLING_JSON" | jq -r '.linter_present')
FORMATTER_PRESENT=$(echo "$TOOLING_JSON" | jq -r '.formatter_present')

# Per-tool detection
echo "$TOOLING_JSON" | jq -r '.linters.golangci'
```

### Docs — Markdown Link Validation

```bash
nightgauge docs check-links [--root DIR] [--target FILE] [--section NAME] [--exclude-templates] [--json]
```

Walks `--root` for `*.md` files and verifies every relative Markdown link
resolves to an existing path. Replaces the bash + `dirname` + `grep` link
chain duplicated across `docs-write` Phase 7 and `update-docs` Phase 4.5
(audit row **B6**). This PR migrates `docs-write` Phase 7 as the proof
consumer; the `update-docs` Phase 4.5 migration is deferred under the same
B6 banner.

The verb is **non-fatal by design** — missing files become entries in
`findings[]`; unreadable files become entries in `warnings[]`. Hard input
errors (unresolvable root, target outside root) exit 2.

External links (`http://`, `https://`, `mailto:`, `tel:`, `ftp://`, `//`)
and in-page anchors (`#section`) are ignored — skills excluded the same
set from their grep patterns. Code-fence content (` ``` ` and `~~~`) is
skipped, matching the AWK fence-toggle filter the skills already used.
Anchors are recorded verbatim in `findings[].anchor` but the anchor target
is not validated in v1.

**Auto-skipped directories** (never descended into): `node_modules`,
`.git`, `dist`, `build`, `coverage`, `.next`, `out`.

**Flags**:

| Flag                  | Default | Behavior                                                                                              |
| --------------------- | ------- | ----------------------------------------------------------------------------------------------------- |
| `--root DIR`          | cwd     | Directory tree to scan.                                                                               |
| `--target FILE`       | _none_  | Restrict validation to a single markdown file (relative to `--root`, or absolute). Errors if outside. |
| `--section NAME`      | _none_  | Restrict validation to links inside the named heading subtree (case-insensitive, ATX headings).       |
| `--exclude-templates` | `false` | Skip `*/skills/*/SKILL.md` and `*/claude-plugins/*/commands/*` files (template content).              |
| `--json`              | `false` | Emit JSON instead of human-readable output. Skills always set this.                                   |

**Exit codes**:

| Code | Meaning                                                  |
| ---- | -------------------------------------------------------- |
| 0    | Scan completed, no broken links                          |
| 1    | Scan completed, one or more broken links found           |
| 2    | Hard error (e.g. unresolvable root, target outside root) |

**JSON output** (`--json`): Schema version `v: 1` — field names are stable
after first merge. `reason` is a closed enum: `file_not_found`,
`outside_root`, `unreadable`.

```json
{
  "v": 1,
  "root": "/abs/path/scanned",
  "files_scanned": 42,
  "links_total": 318,
  "links_broken": 1,
  "findings": [
    {
      "file": "docs/GO_BINARY.md",
      "line": 612,
      "link": "../missing/FILE.md",
      "resolved": "/abs/path/missing/FILE.md",
      "anchor": "",
      "reason": "file_not_found"
    }
  ],
  "warnings": []
}
```

**Examples**:

```bash
# Validate every relative link in the repo (excluding template files)
nightgauge docs check-links --root . --exclude-templates --json

# Validate links inside a specific section of one file
nightgauge docs check-links --target docs/ARCHITECTURE.md --section "Pipeline Lifecycle" --json

# Pipe directly to jq for the broken-link list
nightgauge docs check-links --root . --json | jq '.findings[] | "\(.file):\(.line)  \(.link)  [\(.reason)]"'

# CI: fail the pipeline when broken links appear
nightgauge docs check-links --root . --exclude-templates  # exit 1 on broken
```

### Docs — Snapshot Diffing

```bash
nightgauge docs snapshot-diff --snapshot <snapshot.json> --urls <urls.txt> [--json]
```

Fetches each URL in `--urls`, computes its sha256 hash, and compares against
hashes recorded in `--snapshot`. Replaces the bash + curl + sha256sum chain
in `docs-watch` Phase 4 (audit row **B34**).

**Flags**

| Flag           | Required | Description                                    |
| -------------- | -------- | ---------------------------------------------- |
| `--snapshot`   | yes      | Path to existing snapshot JSON (`pages` object)|
| `--urls`       | yes      | Text file with one URL per line                |
| `--json`       | no       | Emit stable JSON (default: human-readable)     |

**JSON output schema** (v1 — stable):

```json
{
  "v": 1,
  "new":     [{ "url": "...", "hash": "..." }],
  "changed": [{ "url": "...", "hash": "...", "old_hash": "..." }],
  "removed": [{ "url": "..." }],
  "warnings": ["fetch https://...: HTTP 404"]
}
```

Fetch failures for individual URLs are appended to `warnings[]` and skipped
— they do not cause a non-zero exit. Hard input errors (missing files,
malformed JSON) exit 2.

**Exit codes**: `0` completed, `2` hard error.

**Examples**

```bash
# docs-watch Phase 4 — detect content changes
nightgauge docs snapshot-diff \
  --snapshot /tmp/docs-watch-snapshot.json \
  --urls /tmp/docs-watch-urls.txt \
  --json \
  > /tmp/docs-watch-diff.json

# Summarise result with jq
nightgauge docs snapshot-diff --snapshot snap.json --urls urls.txt --json | \
  jq '{new: (.new|length), changed: (.changed|length), removed: (.removed|length)}'
```

### Docs — Pattern Detection

```bash
nightgauge docs detect-patterns --files <glob> [--json]
```

Expands `--files` glob and searches each matched file for keywords belonging to
a closed set of 7 architectural pattern slugs. Replaces the inline bash grep
loop in `docs-write` Phase 1.5 Step 1.5.1 (audit row **B35**).

**Flags**

| Flag      | Required | Description                                    |
| --------- | -------- | ---------------------------------------------- |
| `--files` | yes      | Glob pattern to match source files             |
| `--json`  | no       | Emit stable JSON (default: human-readable)     |

**Pattern slug reference table**

| Slug               | Keywords                                                       |
| ------------------ | -------------------------------------------------------------- |
| `event-system`     | `EventEmitter`, `on(`, `.emit(`, `_onDid`, `vscode.EventEmitter` |
| `auth-security`    | `authenticate`, `authorize`, `middleware`, `guard`, `validateToken` |
| `service-pattern`  | `class.*Service`, `class.*Manager`, `class.*Provider`          |
| `repo-storage`     | `class.*Repository`, `class.*Store`, `db.query`, `prisma.`    |
| `config-system`    | `config`, `settings`, `schema`, `zod`, `Config`               |
| `pipeline-workflow`| `stage`, `orchestrat`, `pipeline`, `PipelineOrchestrator`     |
| `ipc-transport`    | `stdio`, `ipc`, `socket`, `exec`, `spawn`                     |

Only slugs with at least one matching file appear in the output.

**JSON output schema** (v1 — stable):

```json
{
  "v": 1,
  "patterns": [
    { "slug": "event-system", "files": ["packages/extension/src/EventBus.ts"] }
  ],
  "warnings": []
}
```

Unreadable files append a warning and are skipped — they do not cause a
non-zero exit. Invalid glob syntax exits 2.

**Exit codes**: `0` completed (including zero matches), `2` hard error (invalid
glob or missing `--files`).

**Examples**

```bash
# docs-write Phase 1.5 — detect patterns in TypeScript source
nightgauge docs detect-patterns --files "packages/**/*.ts" --json | jq .

# Human-readable summary
nightgauge docs detect-patterns --files "internal/**/*.go"

# Parse matched files for a specific slug
nightgauge docs detect-patterns --files "src/**/*.ts" --json | \
  jq '.patterns[] | select(.slug == "service-pattern") | .files[]'

# Glob matching no files — exits 0 with empty patterns
nightgauge docs detect-patterns --files "nonexistent/*.go" --json
```

### Docs — Version Consistency

```bash
nightgauge docs version-consistency [--root DIR] [--json]
```

Detect project type from root directory markers and validate that version
references in markdown files match the authoritative source-of-truth version.
Replaces the bash project-type detection and version extraction prose in
update-docs Phase 4.6 (audit row **B36**).

**Project type detection order**: `package.json` (nodejs) → `pyproject.toml` /
`setup.py` (python) → `Cargo.toml` (rust) → `go.mod` / `VERSION` (go) →
`*.csproj` (dotnet) → `skills/` directory (skills).

**Flags**:

| Flag | Default | Description |
|------|---------|-------------|
| `--root DIR` | CWD | Directory tree to scan |
| `--json` | false | Emit JSON output (parsed by skills) |

**Exit codes**: `0` = no mismatches, `1` = mismatches found, `2` = hard error.

**JSON schema (v1)**:

```json
{
  "v": 1,
  "root": "/abs/path",
  "project_type": "nodejs|python|go|rust|dotnet|skills|unknown",
  "source_file": "package.json",
  "source_version": "1.2.3",
  "mismatches": [
    {
      "file": "docs/INSTALL.md",
      "line": 42,
      "context": "Install version: 1.2.2 ...",
      "found_version": "1.2.2",
      "expected_version": "1.2.3"
    }
  ],
  "mismatches_count": 1,
  "warnings": []
}
```

**Examples**:

```bash
# Validate version consistency in current directory
nightgauge docs version-consistency --root . --json | jq '.'

# List mismatches only
nightgauge docs version-consistency --root . --json | \
  jq '.mismatches[] | "\(.file):\(.line) expected \(.expected_version) got \(.found_version)"'

# Human-readable output
nightgauge docs version-consistency --root .
```

### Docs — Freshness Check

```bash
nightgauge docs check-freshness [--root DIR] [--json]
```

Walk `--root` for `*.md` files, extract `Updated: YYYY-MM-DD` metadata lines,
and compare each documented date against the most recent git commit date for
that file. Files whose git commit date is newer than their documented date are
flagged as stale. Replaces the bash + git log prose in update-docs Phase 4.8
(audit row **B36**).

**Patterns detected** (case-insensitive, code fences skipped):

- `Updated: 2026-01-22`
- `**Updated**: 2026-01-22`
- `| Updated | 2026-01-22 |`

**Flags**:

| Flag | Default | Description |
|------|---------|-------------|
| `--root DIR` | CWD | Directory tree to scan |
| `--json` | false | Emit JSON output (parsed by skills) |

**Exit codes**: `0` = no stale dates, `1` = stale dates found, `2` = hard error.

**JSON schema (v1)**:

```json
{
  "v": 1,
  "root": "/abs/path",
  "files_scanned": 42,
  "files_with_updated_metadata": 15,
  "stale_findings": [
    {
      "file": "docs/SETUP.md",
      "line": 3,
      "documented_date": "2026-01-15",
      "git_date": "2026-04-20",
      "days_stale": 95
    }
  ],
  "stale_count": 1,
  "warnings": []
}
```

**Examples**:

```bash
# Check for stale Updated: dates
nightgauge docs check-freshness --root . --json | jq '.'

# List stale files only
nightgauge docs check-freshness --root . --json | \
  jq '.stale_findings[] | "\(.file):\(.line) (\(.days_stale) days stale)"'

# Human-readable output
nightgauge docs check-freshness --root .
```

### Pipeline Analysis

```bash
nightgauge pipeline aggregate [--runs N] [--since YYYY-MM-DD] [--until YYYY-MM-DD] [--issue N] [--include analysis] [--json] [--workdir DIR]
```

Aggregate per-stage durations, token counts, model usage, and per-run cost
metrics from `history/YYYY-MM-DD.jsonl` in the clone's pipeline state directory.
Replaces the
~300 lines of inline-Python aggregation duplicated across `pipeline-audit`,
`pipeline-health`, `retro`, and `continuous-improvement` (audit row **B2**).
This PR migrates `pipeline-audit` Phase 2.1 as the proof consumer; the other
three skills are deferred under the same B2 banner.

The verb is **non-fatal by design** — zero records is not an error, missing
history directories return an empty schema, and unknown `--include` values
produce a warning rather than failing.

**Flags**:

| Flag                 | Default | Behavior                                                                               |
| -------------------- | ------- | -------------------------------------------------------------------------------------- |
| `--runs N`           | `0`     | Limit to last N runs by `recorded_at`. `0` means unbounded.                            |
| `--since YYYY-MM-DD` | _none_  | Lower bound (lexicographic filename pre-filter + per-record `started_at` check).       |
| `--until YYYY-MM-DD` | _none_  | Upper bound (forward-compat with pipeline-health's `--until-date`).                    |
| `--issue N`          | `0`     | Filter to a single issue number. `0` means all issues.                                 |
| `--include LIST`     | `""`    | Optional analysis blocks (comma-separated). Currently only `analysis` is recognized.   |
| `--json`             | `false` | Emit JSON instead of human-readable output. Skills always set this.                    |
| `--workdir DIR`      | cwd     | Repository root; `history/` is read from its clone's pipeline state directory. |

**`--include analysis`** adds the size-accuracy / weekly-trend block that the
pipeline-audit skill needs (Issue #1591). Other consuming skills do not need
this block — leave the flag off to skip the extra work.

**Exit codes**:

| Code | Meaning                                                                         |
| ---- | ------------------------------------------------------------------------------- |
| 0    | Aggregate completed (zero records is not an error — emits empty schema)         |
| 1    | History directory missing AND `--workdir` was explicit (callers may ignore)     |
| 2    | Hard error (invalid flag value such as a malformed `--since`, internal failure) |

**JSON output** (`--json`): Schema version `v: 1` — field names are stable
after first merge. The `analysis` block is omitted entirely when
`--include analysis` is not set.

```json
{
  "v": 1,
  "runs_analyzed": 12,
  "date_from": "2026-04-15",
  "date_to": "2026-04-22",
  "filters": { "runs": 12, "since": "", "until": "", "issue": 0 },
  "runs": [
    {
      "issue_number": 42,
      "title": "feat: add foo",
      "outcome": "complete",
      "total_duration_ms": 813341,
      "started_at": "2026-04-22T10:00:00Z",
      "total_input": 304,
      "total_output": 30158,
      "total_cache_read": 5350629,
      "total_cache_creation": 154560,
      "estimated_cost_usd": 3.56,
      "labels": ["type:feature"],
      "size": "M",
      "type": "feature",
      "priority": "high",
      "skipped_stages": []
    }
  ],
  "stage_metrics": {
    "feature-dev": {
      "status": { "complete": 12 },
      "duration_stats": {
        "count": 12,
        "median": 120000,
        "mean": 130000,
        "p90": 180000,
        "min": 50000,
        "max": 220000
      },
      "token_stats": {
        "input": { "count": 12, "median": 100, "mean": 110, "p90": 200, "min": 50, "max": 250 },
        "output": {
          "count": 12,
          "median": 2000,
          "mean": 2100,
          "p90": 3500,
          "min": 1000,
          "max": 4000
        },
        "cache_read": {
          "count": 12,
          "median": 400000,
          "mean": 410000,
          "p90": 600000,
          "min": 100000,
          "max": 700000
        },
        "cache_creation": {
          "count": 12,
          "median": 20000,
          "mean": 22000,
          "p90": 35000,
          "min": 10000,
          "max": 40000
        }
      },
      "models": { "claude-sonnet-4-6": 10, "claude-opus-4-7": 2 },
      "model_sources": { "scheduler": 11, "cli-refusal-fallback": 1 }
    }
  },
  "model_usage": {
    "by_stage": { "feature-dev": { "claude-sonnet-4-6": 10, "claude-opus-4-7": 2 } },
    "by_source": { "feature-dev": { "scheduler": 11, "cli-refusal-fallback": 1 } }
  },
  "analysis": {
    "size_baselines": {
      "S": {
        "count": 5,
        "median_cost": 1.0,
        "avg_cost": 1.1,
        "min_cost": 0.5,
        "max_cost": 1.5,
        "median_duration_ms": 200000,
        "avg_duration_ms": 220000
      }
    },
    "size_accuracy_rates": { "S": { "total": 5, "within_range": 5, "accuracy_pct": 100.0 } },
    "oversized": [],
    "undersized": [],
    "weekly_accuracy": [{ "week": "2026-W17", "total": 12, "accurate": 10, "accuracy_pct": 83.3 }],
    "runs_with_size": 10,
    "runs_without_size": 2
  },
  "warnings": []
}
```

**Schema notes**:

- `runs[]` is the per-run array (renamed from the previous Python aggregator's
  `run_metrics`). `stage_metrics.<stage>` collapses the previous
  `stage_durations` / `stage_statuses` / `stage_tokens` into a single nested
  object.
- `duration_stats` and `token_stats` use linear interpolation between adjacent
  ranks for `p90` (matches numpy.percentile default). `median` is the average
  of the two middle values for even-length lists (matches Python's
  `statistics.median`).
- The aggregator does **not** recompute cache hit rate. Skills that need it
  should read `V2StageTokens.CacheHitRate` from the source records (or compute
  it inline) — drift between Python copies of that formula was the failure
  mode this verb was introduced to prevent.
- `analysis.weekly_accuracy` uses Go's `time.ISOWeek`, which produces the same
  year/week values as Python's `datetime.isocalendar()` for ISO 8601 dates.

**Examples**:

```bash
# Aggregate last 30 runs with the size-accuracy block
nightgauge pipeline aggregate --runs 30 --include analysis --json

# Filter to a single issue across all history
nightgauge pipeline aggregate --issue 3060 --json

# Date-bounded sweep
nightgauge pipeline aggregate --since 2026-04-01 --until 2026-04-22 --json

# Skill consumer pattern (matches health-check Phase 1.1's || fallback)
nightgauge pipeline aggregate \
  --runs "${RUNS_LIMIT}" \
  ${SINCE_DATE:+--since "${SINCE_DATE}"} \
  ${ISSUE_FILTER:+--issue "${ISSUE_FILTER}"} \
  --include analysis \
  --workdir . \
  --json > /tmp/audit_extracted.json 2>/dev/null \
  || echo '{"v":1,"runs_analyzed":0,"runs":[],"stage_metrics":{},"model_usage":{"by_stage":{},"by_source":{}},"warnings":["pipeline aggregate failed"]}' > /tmp/audit_extracted.json
```

#### `pipeline repair-history`

```bash
nightgauge pipeline repair-history [--workdir DIR] [--apply] [--json] [--top N]
```

Collapses duplicate run records in `history/*.jsonl` (the clone's pipeline state
directory) so
each pipeline run occupies exactly one record (Issue #141).

**Reports by default; rewrites only with `--apply`.** Collapsing records is
destructive and irreversible, so the operator sees the shape of the damage —
how many runs, how badly duplicated, whether the directory holds another
repository's runs — before agreeing to it.

Records are grouped by run identity: `run_id` when present, otherwise
`(repo, issue, started_at)` with `started_at` compared as an **instant bucketed
to the second**. The duplicates carry the same instant formatted differently by
each writer (a local offset with microseconds versus a UTC millisecond string),
so exact string matching does not collapse them. Within a group the richest
record survives — the one with the most stages carrying per-stage token data —
so a skeleton can never bury the only measured copy of a run's cost. Non-run
records and unparseable lines are preserved verbatim.

With `--apply`, each daily file is rewritten via temp-file + rename and
`index.json` is rebuilt from the repaired records.

Run records carrying no `repo` are counted and reported but **never relocated**:
nothing on such a record says which repository it belongs to, and guessing a
destination would compound the error that produced it.

```bash
# See what would change — writes nothing
nightgauge pipeline repair-history --workdir .

# Apply after reviewing the report
nightgauge pipeline repair-history --workdir . --apply
```

#### Force-Clear Terminal Bookkeeping (Issue #307)

`ConcurrentPipelineManager.abortAll` waits 30 seconds for running slots to
settle. When a dispatch never settles — a wedged adapter, a stage awaiting an
IPC/`gh` call that ignores the `AbortController`, a hung `git worktree add` —
the deadline force-clears it. Before #307 that branch did nothing but
`slots.clear()`: the issue kept its `processing` queue mark (undispatchable for
good), Go's scheduler never freed its running-slot entry, and no slot teardown
ran.

The force-clear now books the dispatch's terminal state on its behalf, on both
arms of the deadline — slots and *stranded reservations* (a dispatch still
inside worktree creation, which holds a Go scheduler seat from
`AutonomousScheduler.enqueueItem` even though it has no slot yet). What it
performs, omits, delegates, and leaves open is enumerated behavior-by-behavior
in the `force-clear-terminal-bookkeeping` row of
`internal/orchestrator/testdata/terminal_behaviors.json`; that row is the
contract, this section is the summary.

**The extension-side guarantee: exactly one terminal outcome per dispatch.**

Two claimants can reach a dispatch's terminal outcome — the run's own
`runSlotPipeline` and the deadline's force-clear — and the outcome callbacks are
not idempotent: bootstrap turns each into `IpcClient.autonomousComplete`, which
frees the Go scheduler seat, feeds the cascade breaker, and charges the
per-issue lifetime cap. Two mechanisms make the outcome exactly-once:

| Mechanism | What it does |
| --------- | ------------ |
| **Per-dispatch generation** | `startSlot` mints one token per dispatch and stamps it on the slot and its reservation. Issue numbers are not identities — the same issue can be force-cleared and re-queued in one extension-host session — so everything that must tell "this run" from "a later run of the same issue" keys off the generation. |
| **Permanent tombstone** | The deadline records each force-cleared run id in `forceClearedRunIds`, synchronously, before its first `await`. Every terminal boundary in `runSlotPipeline` (outcome dispatch, `catch`, the fenced `finally`) checks it first, so a run that settles an hour later books nothing, releases no re-queued successor's queue mark, and deletes no successor's worktree. There is no release path: a tombstone that can be revoked expires exactly when the wedge is worst. |
| **Synchronous check-and-claim** | At every boundary the tombstone check and the claim of `terminalOutcomeDispatched` are adjacent statements with **no `await` between them**. The extension host is single-threaded, so that pair is atomic — no other task can observe "not tombstoned, not claimed". The force-clear reads the same claim before booking, and stands down when the run took it first. |

**KNOWN EXPOSURE — Go-side late settlement is exactly main's behavior.**

This change is deliberately extension-only. The generation token is never sent
to Go, the force-clear makes no pipeline-runtime IPC call — its only IPC
traffic is `queue.complete` (releasing the processing mark) and
`autonomous.complete` (freeing the scheduler seat), neither of which touches
`s.activeRuntimes` — and `internal/ipc` is byte-identical to `main`. A force-cleared run that later unwedges therefore reaches the IPC
server exactly as it does today: `s.activeRuntimes` is keyed by **bare issue
number**, which is not a run identity, so once the operator has re-queued the
issue the dead run's `notifyStageTransition`, `notifyComplete`,
`notifyPhaseTransition`, `notifyStageProgress` and `setPaused` all resolve to
the *successor's* runtime — its history record and learning outcome can be
written under the successor's `RunID`, and its completion deletes the
successor's runtime and `runtime-<issue>.json`.

That is a pre-existing defect, not a regression introduced here, and
`repair-history` is the after-the-fact repair for the duplicate records it
produces. It is not fixed in this change because the obvious fix is not small: a
per-dispatch identity on the wire makes one at-most-once message
(`status:"initialized"`) load-bearing for a run's entire Go-side existence, and
a lost or slow one silently locks a live run out of every write — no run record,
no learning outcome, no telemetry, frozen UI. Re-keying the runtime registry by
run identity, with a handshake that is self-healing rather than
single-message-fatal, is ADR-scale work tracked as issue #370.

**Now decided — see [Run Identity Keying](#run-identity-keying-issue-370--adr-017)
and [ADR 017](decisions/017-runtime-identity-keying.md).** The latch-on-
`initialized` design described in the paragraph above is the one that was
refuted, by a probe showing a live successful run locked out of every write. The
adopted design re-asserts the identity on **every** message, so no single
message is load-bearing, and it **unifies** the generation token with the run
identity rather than adding a second one: `slot.generation` becomes
`slot.runId`, `forceClearedGenerations` becomes `forceClearedRunIds` with the
same permanence and no release path, and the three await-free check-and-claim
boundaries are preserved unchanged. **Landed for the extension emitter in
ADR-017 step 3:** the id is a UUIDv7, it is installed on the slot's own
`PipelineStateService` via `beginRun`, and every `pipeline.*` call the run makes
now carries it. The SERVER still resolves by issue number and accepts-and-
ignores the id until the step-4 re-key, so the consequence named below is
unchanged until then.

One consequence worth naming: because the force-clear makes no pipeline-runtime
IPC call (`queue.complete` and `autonomous.complete` never touch the runtime
registry), the dead run keeps its `activeRuntimes` entry for the life of the
server. Orphan
reconciliation (#44) skips issues with a live runtime, so a force-cleared hung
run's `pipeline_done` is emitted from the preserved `runtime-<issue>.json` **at
the next server start only** — the `workspace.setRoot` reconcile call site skips
it. The force-clear deliberately does not delete that snapshot: for a run that
stays hung forever it is the only remaining path to a terminal event, and a
paused snapshot additionally powers the pause-restore prompt.

ADR 017 closes that consequence three ways: the force-clear gains an explicit
`pipeline.abandonRun {runId, reason}` call, the reconcile skip predicate becomes
"this **run** is live" (non-terminal entry **and** a `LastSeen` lease) instead of
"this issue has an entry", and the abandoned run's terminal event is emitted from
its own claimed snapshot. Paused snapshots stay exempt, so the pause-restore
prompt is unaffected.

#### Branch Identity (Issue #397)

The `branch` key on a history record is **always present**. `""` means "no
branch could be determined for this run"; a non-empty value means a branch that
actually resolved. Nothing fabricates one.

Two writers used to emit a synthetic `feat/{issue}` when nothing named a
branch — `state.HistoryWriter.BuildV2Record` (every completed run) and
`orchestrator.SynthesizeOrchestratorCrashRecord` (every crash record with a
positive issue number). Both are gone: a record that knew nothing was
byte-indistinguishable from one that knew, so the value was unfalsifiable. #299
fixed the resolution (worktree-first lookup); #397 removed the fallback that hid
what was left.

The contract lives in the **bytes**, so `V2RunRecord.Branch` and
`V2IndexEntry.Branch` carry no `omitempty`: an absent key means a pre-#397
record or a foreign producer, which is a different fact from "undetermined".
Both TypeScript readers tolerate either shape (the V1/V2/V3 schemas use
`z.string().default("")`, `DashboardState` coerces with a `typeof` check) — that
tolerance is why the writer must keep the two apart, not a licence to merge
them. The scheduler still logs which run failed to resolve a branch, since the
empty value on disk names no issue.

Records written before #397 may carry a synthetic `feat/{issue}` and cannot be
distinguished after the fact; no migration is offered.

- Pinned by `TestScheduler_RecordV2History_UnresolvedBranch_KeyPresentEmptyMeansUndetermined`
  and `TestSynthesizeOrchestratorCrashRecord_NeverFabricatesABranch`
  (`internal/orchestrator/`).
- Real captured records live in
  `packages/nightgauge/tests/fixtures/undetermined-branch/`, regenerated
  by `scripts/capture-undetermined-branch-fixture.sh`.

### Modernize — Assessment Aggregation

#### modernize aggregate-findings

```bash
nightgauge modernize aggregate-findings [--workdir DIR] [--out FILE] [--json]
```

Reads the three assessment reports (health, security, test scaffold) from
this checkout's `reports/` (`nightgauge layout path checkout reports`), applies severity normalization, deduplicates overlapping
findings, and outputs a single stable JSON structure. Replaces the shell+jq
extraction previously inlined in modernize-plan SKILL.md Phase 2.1–2.4
(audit row **B31**).

**Input files** (read from the `--workdir` checkout's `reports/`):

| File | Produced by |
| ---- | ----------- |
| `health-report.json` | `/nightgauge:health-check` |
| `security-audit.json` | `/nightgauge:security-audit` |
| `test-scaffold-report.json` | `/nightgauge:test-scaffold` |

At least one input file must be present. Missing files are listed in
`sources_missing` and do not cause a non-zero exit.

**Flags**:

| Flag | Default | Behavior |
| ---- | ------- | -------- |
| `--workdir DIR` | cwd | Checkout whose `reports/` holds the inputs |
| `--out FILE` | — | Write JSON output to file instead of stdout |
| `--json` | `false` | Emit JSON to stdout (skills always set this) |

**Severity normalization** (health-check only — security-audit passes through):

| Health-check status | Canonical severity |
| ------------------- | ------------------ |
| `critical` | `critical` |
| `poor` | `high` |
| `fair` | `medium` |
| `good` | `low` |
| `excellent` | `info` |
| _(unknown)_ | `info` |

**Deduplication**: key = `source_dimension + "::" + lowercase(title)`. When
two findings share a key, the one with the longer `recommendation` string is
kept; the other's ID is recorded in `merged_from`.

**Exit codes**:

| Code | Meaning |
| ---- | ------- |
| 0 | Success |
| 2 | Hard error (no inputs found, I/O failure, malformed JSON) |

**Output schema (v1)**:

```json
{
  "v": 1,
  "sources_read": ["health-check", "security-audit"],
  "sources_missing": ["test-scaffold"],
  "findings": [
    {
      "id": "health-check::dependency_health::0",
      "title": "Outdated lodash",
      "description": "lodash is 4 major versions behind",
      "recommendation": "Run npm update lodash",
      "source": "health-check",
      "source_dimension": "dependency_health",
      "severity": "high",
      "merged_from": []
    }
  ],
  "summary": {
    "total_findings": 42,
    "after_dedup": 38,
    "by_severity": {"critical": 2, "high": 8, "medium": 15, "low": 10, "info": 3},
    "deduplication_rate": 0.095
  },
  "generated_at": "2026-05-16T12:00:00Z"
}
```

**Skill consumer** (modernize-plan Phase 2.1–2.4):

```bash
AGGREGATE_OUT=$(mktemp /tmp/aggregate-findings-XXXXXX.json)
nightgauge modernize aggregate-findings \
  --workdir "$ASSESS_PATH" \
  --out "$AGGREGATE_OUT"
cat "$AGGREGATE_OUT" | jq '.summary'
```

---

### Configuration

```bash
nightgauge config show [--key <dotted.path>] [--json] [--raw]
```

Renders the merged effective configuration loaded by `internal/config.Load`,
emitted in the canonical on-disk YAML schema regardless of which on-disk
format (nested or legacy flat) was used. Replaces brittle `grep | awk` and
`yq` patterns scattered across SKILL.md files (audit row B11).

**Flags**:

| Flag           | Default | Behavior                                                                                        |
| -------------- | ------- | ----------------------------------------------------------------------------------------------- |
| `--key <path>` | _none_  | Print only this dotted path (e.g. `project.number`, `autonomous`). Omit to print full config.   |
| `--json`       | `false` | Emit JSON instead of YAML. Combinable with `--key`.                                             |
| `--raw`        | `false` | Strip YAML quoting and trailing newline from a scalar leaf. Requires `--key` on a scalar value. |

**Key syntax**: dotted mapping paths only (e.g. `project.owner`,
`autonomous.scan_interval`). Sequence indexing is not supported — sub-documents
containing sequences are emitted as YAML/JSON sub-trees.

**Exit codes**:

| Code | Meaning                                                              |
| ---- | -------------------------------------------------------------------- |
| 0    | Success — value or sub-document printed to stdout                    |
| 1    | Failure — config could not be loaded, key not found, or invalid args |

When `--key` resolves to nothing, `key not found: <path>` is printed to stderr
and the binary exits 1. This makes it safe to use as a deterministic value
source in shell scripts with a `||` fallback:

```bash
PROJECT_NUMBER=$(nightgauge config show --key project.number --raw 2>/dev/null \
  || grep "number:" .nightgauge/config.yaml | awk '{print $2}')
```

**Examples**:

```bash
# Full effective config as YAML
nightgauge config show

# A single scalar value (shell-friendly)
nightgauge config show --key project.number --raw

# A sub-document as JSON
nightgauge config show --key autonomous --json
```

> Source attribution (`[default|global|project|env]` annotations), env-var
> overlay, and global-config merging are intentionally out of scope for this
> verb. Those richer views remain in the user-invocable
> `nightgauge-config-show` skill.

```bash
nightgauge config init --owner <login> [--owner-type org|user] [--repo <name>] \
  [--project <N>] [--out <path>] [--force] [--no-fetch] [--json]
nightgauge config init --detect [--owner-type org|user] [--out <path>] [--force] [--json]
```

Renders the canonical `.nightgauge/config.yaml` template (audit row
B10). Replaces the inline YAML heredocs in `nightgauge-repo-init` Phase
6 and `smart-setup` Step 5.8 with one deterministic verb so both skills
agree on the exact template shape — header, comments, ordering, and the
nested `project.fields.{status,priority,size}` schema understood by the Go
parser.

**Modes**:

- **Offline** (no `--project`, or `--no-fetch`): emit the template with
  `<PROJECT_NUMBER>` / `<*_OPTION_ID>` tokens intact. Suitable for
  dev-container bootstrap or before the GitHub project exists.
- **Online** (`--project N`): query GitHub once via the existing
  `internal/github.ProjectService.SnapshotFields` cache, substitute the
  discovered project ID + Status/Priority/Size field IDs, and emit a
  fully-populated config.
- **Detect** (`--detect`): take the owner and repository from the `origin`
  remote and write a config with no project linked (`number: 0`, an empty
  `id`, no `fields` block). This is the only offline form that loads
  (`<PROJECT_NUMBER>` does not parse as an integer); the VS Code Initialize
  Repository command uses it. Unless `--owner-type` is given it makes one
  GitHub query (`repositoryOwner`) for the owner's account type; when that type
  cannot be determined (no token, offline, `--no-fetch`) it fails, writes
  nothing, and asks for `--owner-type user` or `--owner-type org`. With no
  GitHub `origin` it fails and writes nothing. Refuses `--owner`, `--repo` and
  `--project`.

**Flags**:

| Flag              | Default                        | Behavior                                                                        |
| ----------------- | ------------------------------ | ------------------------------------------------------------------------------- |
| `--owner <login>` | _required_ without `--detect`  | GitHub project owner (org or user login)                                        |
| `--owner-type`    | `org`; looked up for `--detect` | `org` or `user` — must match the project's owner type                          |
| `--repo <name>`   | _empty_                        | Default repo name; empty emits the `<REPO_NAME>` placeholder                    |
| `--project <N>`   | `0`                            | Project V2 number; `0` emits placeholders for every project ID                  |
| `--out <path>`    | `.nightgauge/config.yaml` | Output path; use `-` to write to stdout                                         |
| `--force`         | `false`                        | Overwrite an existing file at `--out`                                           |
| `--no-fetch`      | `false`                        | Skip GitHub queries; emit field-ID placeholders; `--detect` needs `--owner-type` |
| `--json`          | `false`                        | After writing, print `{"path":"...","wrote":true}` to stdout (machine-readable) |
| `--detect`        | `false`                        | Owner/repo from `origin`, owner type from GitHub; loadable config, no project  |

**Ignore rules**: when `--out` is a `.nightgauge/config.yaml`, the verb also
ensures the `.nightgauge/` ignore rules in that repository (also when it
refuses to overwrite an existing file), as the
extension does on activation and `serve` does at startup. A missing
`.nightgauge/.gitignore` is written from the template the binary embeds
(`internal/scaffold/nightgauge.gitignore`); an older untracked copy is
rewritten, keeping its `Local additions`; an older committed copy is left
untouched and the current rules go to the repository's `info/exclude`
(`git rev-parse --git-path info/exclude`, so a linked worktree writes the
shared one; a symlinked target is refused). Outside a git work tree nothing is
written. The outcome is printed to stderr as `ignore rules: <action> ...` and,
with `--json`, added as an `ignore_rules` object with `action` (`created`,
`updated`, `deferred`, `current` or `skipped`), `path`, `note`, `changed`
and `carried`. Failing to ensure them is a warning on stderr (and
`ignore_rules_error` in `--json`), never a non-zero exit. See
[CONFIGURATION.md § Gitignore Entry](CONFIGURATION.md#gitignore-entry).

**Exit codes**:

| Code | Meaning                                                                       |
| ---- | ----------------------------------------------------------------------------- |
| 0    | Success — file written (or printed to stdout when `--out -`)                  |
| 1    | Failure — missing required flag, GraphQL error, file exists without `--force` |

**Examples**:

```bash
# Offline: placeholder template safe to commit
nightgauge config init --owner nightgauge --repo nightgauge

# Online: fully populated against GitHub project board #1
nightgauge config init --owner nightgauge --owner-type org \
  --repo nightgauge --project 1

# Replace an existing config (matches "Replace with fresh config" prompt)
nightgauge config init --owner nightgauge --project 1 --force

# Dry run — emit to stdout for inspection
nightgauge config init --owner nightgauge --project 1 --out -
```

> The verb is intentionally init-only. The "Update field IDs only" branch of
> the `nightgauge-repo-init` Phase 6 prompt continues to be handled by
> the AI layer using `Edit` on the `project:` block — encoding a
> diff-and-merge mode in the verb is tracked under audit row B9
> (`config sync-fields`).

### OpenCode — Per-Run Config (ADR-022)

```bash
nightgauge opencode config --stage <stage> --worktree <path> --json \
  [--repo <owner/name>] [--model <provider>/<model>] [--max-turns <n>] \
  [--max-tokens <n>] [--run-id <uuid>]
```

Prints what an `opencode` spawn for the stage is given, so a caller outside the
Go path (the SDK) runs OpenCode under the same bytes as the Go adapter. It runs
the adapter's own checks in the manager's order (`PreDispatch`, the model
check) and its preparation (`adapters.PrepareOpenCodeRun`): the run's root is
created, or reused for `--run-id`, and the endpoint's base URL and the
baseline steering are written to 0600 files in it. The config names the
worktree's own steering file, the files it imports and that steering file as
`instructions`, and holds the MCP servers `--repo`'s default branch defines
at its head, which the verb reads from GitHub in one query bounded to 15
seconds, with credentials as `{env:VAR}` references (ADR-022 § 8); nothing is
written into the worktree, and nothing of the worktree's repository is read
for the servers. Without `--repo`, or when GitHub cannot be read, the stage
gets no MCP server and stderr says why. A server whose variable holds a value
OpenCode cannot paste into its config text, in the environment OpenCode is
spawned with, is left out, and a dispatch whose `ANTHROPIC_API_KEY` holds one
is refused. A config whose `OPENCODE_CONFIG_CONTENT=<config>` string would
exceed 120 KiB, below Linux's 128 KiB limit on one environment string, is
refused with an error naming its size (#3628). Without `--run-id` a
new root is minted, and a root no stage uses for 7 days is swept.
`--max-turns` becomes the steps cap of the build agent and each subagent, 200
when it is 0. The cap is advisory on OpenCode 1.18.30 (ADR-022 § 7): the
caller enforces the turn budget on the stream. The model defaults to
`opencode.model` from the machine-tier config; see
[SETTINGS_ARCHITECTURE.md](SETTINGS_ARCHITECTURE.md#the-opencode-block). The
adapter's warning and notices go to stderr.

| Field            | Meaning                                                                                                   |
| ---------------- | --------------------------------------------------------------------------------------------------------- |
| `schema_version` | Output version (`1.3`); a caller refuses an unknown major version                                         |
| `config_content` | `OPENCODE_CONFIG_CONTENT`, the per-run OpenCode config                                                    |
| `env`            | Every variable the spawn sets from the run, the config included; no secret                                |
| `env_withhold`   | The inherited variables the spawn must not get: every one in `names`, and every one starting with one of `prefixes` that is not in `keep`; remove them before adding `env`. `names` includes every credential in the verb's environment the stage credential allowlist withholds, less those the operator's part of the config (not a repository MCP server) references as `{env:NAME}` and those in `NIGHTGAUGE_STAGE_ENV_ALLOW` |
| `plugin_dir`     | Where OpenCode loads the run's plugins from                                                               |
| `run_dir`        | The run's private root                                                                                    |
| `non_loopback`   | `false` only for a declared model server on this machine; `true` elsewhere and for any hosted provider    |
| `binary`         | Absolute path of the `opencode` the version policy checked; spawn this one                               |
| `run_id`         | The run identity `run_dir` is named by: `--run-id`, or the one minted                                     |
| `plugin_version` | The `plugin_version` the plugin's handshake sentinel (`env`'s `NIGHTGAUGE_OPENCODE_PLUGIN_SENTINEL`) must carry |

A caller that removes the `env_withhold` variables from its environment, then
adds `env`, gives the child what the Go path gives it, apart from the
adapter's per-spawn exports (such as `OPENCODE_SERVER_PASSWORD`).

The SDK's OpenCode adapter runs this verb for every stage
(`packages/nightgauge-sdk/src/cli/adapters/opencodeRunConfig.ts`, #1648): the
binary is `NIGHTGAUGE_BIN`, else `nightgauge` on `PATH`, run in the stage's
worktree. It passes the stage's turn budget as `--max-turns`, the pipeline
run's UUIDv7 identity as `--run-id` and the root of the stage's own SKILL.md
as `--skills-root`, and the stage fails
before any `opencode` starts when the verb fails, times out (15 s) or prints a
`schema_version` whose major it does not know. It checks the plugin handshake
the way the Go manager does (#1804). `TestOpenCodeConfigGolden` pins the
verb's output and the Go spawn's environment for fixed inputs to
`internal/execution/adapters/testdata/opencode_config_golden.json`, which the
SDK's tests feed through the SDK path.

With `--skills-root` named, a stage whose SKILL.md is not found under it fails
the verb rather than printing a config whose permission map denies every tool;
without it, the verb still prints that config with a stderr notice.

```bash
nightgauge opencode cleanup --run-id <uuid>
```

Deletes the per-run root `nightgauge opencode config` created for a run id
(`adapters.RemoveOpenCodeRunRoot`: an id that is not a run identity, or a root
that is a link or outside the runs directory, is refused; a missing root is
not an error). The SDK runs it when a query whose root was minted for it ends,
and when a pipeline run whose stages shared a root ends, as the Go scheduler
deletes the root at every terminal outcome (ADR-022 § 22).

It exits 1, with nothing on stdout, wherever the adapter refuses a dispatch
before spawning:

- **Worktree:** an `opencode:` block in the worktree's committed config.
- **Credentials:** an `anthropic/` model while `ANTHROPIC_API_KEY` is unset,
  or while it holds a value OpenCode cannot paste into its config text; a
  model on a forge or cloud platform provider (such as `github-copilot/*`).
- **Gate:** `NIGHTGAUGE_EXPERIMENTAL_OPENCODE=1` is not set.
- **Binary and version policy (ADR-022 § 20):** an `opencode.binary` pin
  that is not an absolute path, or that names something that cannot be run,
  is not a file or is not executable; no pin and no `opencode` on `PATH`; a
  version that cannot be read, or one below the manifest's `fail_closed`
  floor. Each names `nightgauge opencode install` as its remedy. A version newer than
  the manifest's `max_tested` is never refused or warned about.
- **Model:** a model that is not `<provider>/<model>`; an `anthropic/` model
  OpenCode's bundled catalog does not list, or one of its fast-mode entries
  (such as `anthropic/claude-opus-5-fast`, whose served model the per-run
  config cannot pin); a provider key that is neither a declared endpoint nor
  one OpenCode knows.
- **Endpoints:** an endpoint limit that is 0 or missing; a `base_url` that is
  not `http`/`https` or carries credentials.
- **Machine config:** unless `opencode.inherit_user_config` is on, managed
  OpenCode config on the machine. A populated `~/.opencode` is no longer
  refused: a run that does not inherit gets its own `HOME`.

### OpenCode — Managed Install

```bash
nightgauge opencode install
```

Installs the `opencode` build the compat manifest's `max_tested` names, the
remedy every OpenCode version refusal and `nightgauge doctor` print (#3300,
#3383). The download and the check run in Go (`adapters.InstallManagedOpenCode`);
no shell download command is carried in the binary or printed:

1. Downloads the manifest's `install.installer` over https only (a redirect
   off https is refused) to a private temporary file, up to 4 MiB, hashing it
   as it is written.
2. Refuses the file unless its sha256 is the manifest's
   `install.installer_sha256`. A refused file is removed, and nothing runs.
3. Runs `bash <installer> --no-modify-path --version <max_tested>` with the
   caller's terminal.
4. Prints the path to pin: `opencode.binary: ~/.opencode/bin/opencode` (as an
   absolute path) in the machine-tier config.

It exits 1, with no success line, on an installer URL that is not https, a
manifest with no pinned sha256 or `max_tested`, a download that fails, is not
HTTP 200 or is over the size cap, a digest mismatch (the error names both
digests), or an installer that exits non-zero.

### knowledge — Knowledge Base Operations

```bash
# Scaffold a knowledge directory for an issue
nightgauge knowledge scaffold --issue-number N --title "Issue title" \
  [--knowledge-enabled true|false] [--workspace-scoped true|false] \
  [--criteria "Criterion"] [--json]

# Prune empty (boilerplate-only) knowledge directories
nightgauge knowledge prune [--dry-run] [--json]

# Generate the knowledge index (README.md)
nightgauge knowledge index [--json]
nightgauge knowledge index --cross-repo --workspace --limit 20 --json
nightgauge knowledge index --cross-repo --limit 5 --json
nightgauge knowledge index --workspace --json
nightgauge knowledge index --skip-if-tracked --cross-repo --workspace --json

# Render the ## Knowledge section for a PR body
nightgauge knowledge render-pr-section --issue N [--workdir <path>]

# Rank ADR graduation candidates for an issue (read-only)
nightgauge knowledge graduate-candidates <issue> [--min-score N] [--json]

# Graduate an ADR — auto-mode (default ritual) or manual override
nightgauge knowledge graduate <issue> --auto \
  [--adr-index N] [--dry-run] [--all-candidates] \
  [--base <branch>] [--repo owner/name] [--forge github] [--json]
nightgauge knowledge graduate <issue> --section <docs#anchor> --adr ADR-NNN [--json]

# Report whether a checkout commits its knowledge base (JSON)
nightgauge knowledge tracked [--workdir <path>]
```

**scaffold** creates `.nightgauge/knowledge/features/{N}-{slug}/` with
`PRD.md` and `decisions.md` template files. Idempotent — safe to re-run;
returns `"skipped": true` when the issue already has a directory. That one is
reused whatever its slug, found by number under `features/` and then `epics/`, so
a retitled issue keeps its directory (#4393). `--criteria` is
repeatable to inject acceptance criteria into `PRD.md`. Run from a
pipeline worktree, it creates the directory in the main checkout, or in the
worktree itself when that worktree tracks its knowledge base (`knowledge
tracked`, #4276). `--json` reports `knowledge_path`, `prd_path` and
`decisions_path` as absolute paths (#2194). Every `knowledge` verb except
`tracked` resolves its knowledge base the same way; sibling repositories, the
workspace root with its entries, configuration and telemetry always come from the
main checkout.

`--knowledge-enabled` defaults to `true`, matching the `knowledge.enabled`
config default (ADR-020). When `--knowledge-enabled false` is passed, the
command exits 0 immediately and
returns `{"skipped": true, "skip_reason": "knowledge.enabled=false in config"}`.
This allows consuming shell scripts to gate scaffolding on the config flag
without running Node/Python interpreters. The `--workspace-scoped` flag is
accepted for symmetry but does not affect per-issue scaffold behavior (it gates
workspace-level operations such as `workspace-init`).

**prune** removes knowledge directories whose `.md` files contain only
boilerplate content (no real text beyond headings, table structure, and HTML
comment placeholders). Use `--dry-run` to preview what would be deleted. Mirrors
the `KnowledgeService.pruneEmpty()` threshold: ≥30 non-whitespace chars required
to be considered substantive.

**index** generates the Open Knowledge Format bundle index: `index.md` at the
knowledge root and one per category, plus `log.md` derived from the telemetry
event stream. `index.md` and `log.md` are the two files every OKF consumer
reads first; without them a bundle is a folder of loose files.

The root `index.md` carries `okf_version: "0.2"` in its frontmatter, and each
page is `# <Category>` sections of `* [Title](/bundle/path) - description`
bullets. Titles and descriptions come from the entry's frontmatter, falling
back to its first H1 and first prose paragraph — so the index supports picking
an entry without opening it, which the old table of issue numbers and
filenames could not.

Output is deterministic: categories and entries are sorted, where the previous
implementation iterated a Go map and produced a different section order on
every run of the same command.

`log.md` is newest-date-first `## YYYY-MM-DD` headings with one
`* **<Event>**: [path](/bundle/path)` bullet per scaffold, write, graduate and
prune event in the last 90 days. Reads and recalls are excluded: it is a change
history, not a usage log. It is written best-effort — a missing or unreadable
event stream never fails the index the pipeline depends on.

`README.md` is no longer written anywhere under the knowledge root. It stays in
the reserved-name set so a base written by an older binary does not suddenly
index its old table of contents as an entry.

**Reserved names.** `index.md`, `log.md`, `README.md` and `_template.md` are
navigation and template files, skipped by every walker: the metadata index, the
recall corpus, the conformance check, the PR-body renderer and the cross-repo
and workspace scans. That set has exactly one definition (`okf.IsReservedEntry`)
— five separate `!= "README.md"` filters used to disagree about it, which is
why `_template.md` leaked into three scan results as though it were an entry.

Optional flags extend the JSON output with cross-repository and workspace-level
knowledge context:

- `--cross-repo` — reads `.vscode/nightgauge-workspace.yaml` and enumerates
  `.md` files (excluding reserved names) under each sibling repo's
  `.nightgauge/knowledge/` directory. Repos whose knowledge directory is
  absent are silently skipped. No-op when the workspace config file is missing.
- `--workspace` — enumerates top-level `.md` files under
  `.nightgauge/knowledge/{product,cross-repo,architecture}/` in the current
  repo. Categories with no qualifying files are omitted.
- `--limit N` (default 20) — maximum entries per repository (for `--cross-repo`)
  or cumulative cap across all categories (for `--workspace`).

`--skip-if-tracked` writes no index when git tracks the knowledge base
(`knowledge tracked`) in the starting checkout or the main one. The entries are
still listed, `index_path` is `""`, and the reason goes to stderr. In any other
repository the flag changes nothing. Unattended steps pass it.

When `--json` is combined with `--cross-repo` or `--workspace`, the output
includes additional fields:

```json
{
  "index_path": ".nightgauge/knowledge/index.md",
  "cross_repo_knowledge": [
    { "repo": "platform", "path": "path/to/knowledge", "entries": ["features/1-slug/PRD.md"] }
  ],
  "workspace_kb": [
    {
      "namespace": "product",
      "path": ".nightgauge/knowledge/product",
      "entries": ["overview.md"]
    }
  ]
}
```

`cross_repo_knowledge` and `workspace_kb` are only present in the output when
the respective flag is set. Existing callers that do not pass these flags see no
change in output.

**tracked** prints `{"workdir": "<absolute path>", "tracked": true}` when the
checkout's `.nightgauge/.gitignore` un-ignores `knowledge/`, and
`"tracked": false` otherwise, exiting 0 for both. It asks git, so later rules
that ignore the directory again count. A directory outside git, a repository
without that managed file and a failed git call all answer `false`. It judges
the checkout it is given, not the main checkout: a worktree on another branch
can answer differently. The same check decides `pr-create`'s
[knowledge commit](PR_CREATE_STAGE.md#the-knowledge-commit), the workspace seed at
issue pickup, `knowledge index --skip-if-tracked`, and the pr-merge skill's prune
and index steps.

**render-pr-section** emits the Markdown `## Knowledge` block for the PR body
of the given issue. Walks `.nightgauge/knowledge/features/{N}-*/` and
emits one bullet per top-level `.md` file (excluding `README.md` and
`_template.md`). Well-known filenames (`PRD.md`, `decisions.md`)
render with fixed descriptions in deterministic order; remaining files render
with title-cased labels in case-insensitive alphabetical order. Prints nothing
and exits 0 when the directory is missing or contains no qualifying entries.
Consumed by `pr-create` Phase 1.7 to replace a fixed-dictionary bash loop.

**validate** checks a knowledge base two ways.

With an issue number it runs the decisions-population gate (tradeoff signals
without an ADR block) **and** the frontmatter conformance check on that issue's
knowledge directory. With `--conformance` and no issue number it sweeps the
whole base.

```bash
nightgauge knowledge validate <issue-number> [--json] [--workdir <path>]
nightgauge knowledge validate --conformance [--fix] [--json] [--workdir <path>]
```

| Flag | Type | Description |
| --- | --- | --- |
| `--conformance` | bool | Sweep the whole knowledge base; no issue number |
| `--fix` | bool | With `--conformance`: stamp a type and `process:knowledge-migrate` provenance onto entries without a frontmatter block or type |
| `--workdir` | string | Workspace root (default: cwd) |
| `--json` | bool | Output as JSON |

Conformance means: every non-reserved `.md` under the knowledge root carries a
parseable frontmatter block with a non-empty `type`. Reserved names
(`index.md`, `log.md`, `README.md`, `_template.md`) and dot-directories are
skipped. Unknown keys, unknown `type` values and missing optional fields are
never violations; an authored `recorded_from` or `recorded_to` is, even without an
`ng:` block. Violation reasons are `no_frontmatter`,
`unparseable_frontmatter` and `missing_type`, plus seven `ng_*` reasons for the
optional `ng:` block, which also name the `key`; see
[KNOWLEDGE_BASE.md](KNOWLEDGE_BASE.md#conformance-enforcing-the-contract). Paths
are relative to the checked root so output is stable across machines.

`--fix` never rewrites a block it could not parse, or an entry that only has
`ng_*` violations — what the author meant is not something to guess at.

**Exit codes**: `0` when everything conforms; `1` on any violation. With an issue
number, a missing plan file is an error too, unless `knowledge.require_decisions` is
`false`: the reason goes to stderr, and `decisions` is `null` under `--json`. This holds
under `--json` too: the JSON branch encodes the result and *then* returns the
error, so a scripted caller's exit code follows the verdict.

**Enforcement.** The conformance check runs before every merge on the issue's
own knowledge directory — in the deterministic pr-merge runner (which punts
with reason `knowledge-non-conformant`) and in the pr-merge skill's Phase 6
include. The deterministic runner is the default path, so a gate only in the
skill would be unenforced on every normal run. Scoping to one issue keeps a
stale entry from an unrelated issue out of somebody else's merge.

**export** copies the knowledge base to a directory with every wiki-link
resolved to a bundle-absolute markdown link.

```bash
nightgauge knowledge export --okf <dir> [--workdir <path>] [--json]
```

| Flag | Type | Description |
| --- | --- | --- |
| `--okf` | bool | **Required.** Export in Open Knowledge Format; the only format |
| `--workdir` | string | Workspace root (default: cwd) |
| `--json` | bool | Output the file count, resolved-link count and warnings as JSON |

Wiki-links stay the authoring syntax — terse, and they survive a file move —
but they are readable by no consumer we did not write, so an OKF reader sees
nodes and no edges. The export resolves them so the bundle needs no translation
layer and no Nightgauge dependency.

Entry bodies are resolved; frontmatter is re-attached byte for byte, because it
is a machine contract rather than prose. Reserved files (`index.md`, `log.md`)
are copied verbatim — they are navigation and their links are already
bundle-absolute. Code spans are left alone, so an entry documenting the
wiki-link syntax keeps its examples.

An issue-ref resolves to a FILE, not the issue directory: a directory renders
no edge. Preference is `decisions.md`, then `PRD.md`, then the first entry
alphabetically.

**Degradation**: an unresolvable link becomes its display text with a warning
on stderr — never dropped silently, and the exported bundle carries no `[[`
outside a code example. This differs from `knowledge render`, which keeps
literal brackets: brackets are a visible "fix me" for a human reading the base
in place, and noise a bundle consumer cannot act on.

**Containment**: a resolution whose cleaned path leaves the bundle root is
rejected, including one reached through a symlink. `[[repo:path]]` is outside
the bundle by definition and degrades. The export directory must not be inside
the knowledge root.

The exported bundle is run through the conformance check before the command
exits, so a bundle that would fail an external consumer's check fails here
first. So does an entry with an `ng_*` violation; `ng.capability` is checked
against the source workspace's `capabilities.yaml`.

**Exit codes**: `0` on a clean export; `1` on a missing base, a rejected target
directory, or a conformance violation in the result. Warnings alone do not fail
the export.

**stamp** records provenance on a knowledge entry. It is the only way to change the
`generated`, `verified`, `sources`, `status` and `stale_after` frontmatter
fields of an existing entry — skills and stages call it instead of editing frontmatter with `sed` or
a heredoc, so every value has been through the same validation.

```bash
nightgauge knowledge stamp <path> \
  [--stage <stage>] \
  [--generated-by <actor>] \
  [--verified-by <actor>] \
  [--source <uri>]... \
  [--status draft|stable|deprecated] \
  [--stale-after <rfc3339>] \
  [--workdir <path>] \
  [--json]
```

| Flag | Type | Required | Description |
| --- | --- | --- | --- |
| `--stage` | string | no | Pipeline stage; the binary builds the `generated` actor from it and `NIGHTGAUGE_DISPATCH_MODEL`. Not with `--generated-by` |
| `--generated-by` | string | no | Actor that produced the entry; replaces `generated` |
| `--verified-by` | string | no | Actor confirming the entry; appended to `verified` |
| `--source` | string[] | no | Material the entry was derived from; repeatable |
| `--status` | string | no | Lifecycle status: `draft`, `stable`, `deprecated` |
| `--stale-after` | string | no | RFC3339 instant past which the entry is not current guidance |
| `--workdir` | string | no | Workspace root (default: cwd) |
| `--json` | bool | no | Output the merged frontmatter and a `changed` flag |

At least one field flag is required — an empty stamp is an error, not a silent
no-op write.

**The body is never touched.** The file is split, only the frontmatter block is
rebuilt, and the two are re-joined.

**Merge rules.** `generated` is replaced (it names the last producer, it is not
a log). `verified` appends unless an event with the same actor exists, and
de-duplication is on the actor **alone** — `at` differs on every run, so a
`by`+`at` key would append forever and make retro non-idempotent. `sources`
appends unless an entry with the same resource exists. `status` and
`stale_after` are set only when passed, never cleared. Setting `status` leaves a
stored `ng.lifecycle` as it is, so edit the two together.

**Actors** take one of three forms: `<producer>/<version>` for an agent stage
and its model (`feature-dev/claude-sonnet-5`), `human:<id>` for a person,
`process:<id>` for a deterministic writer. Validated against
`^([a-z0-9._-]+/[A-Za-z0-9._-]+|human:\S+|process:\S+)$`.

**Containment.** `<path>` must resolve inside `.nightgauge/knowledge/` — this
is the first knowledge verb that takes a path from the command line rather than
deriving it from an issue number. A `--source` is an `https://` URL
without a user name or password, a bundle-absolute path beginning with `/`, or a repository-relative path that
resolves inside the repository after cleaning and symlink evaluation. A
rejected stamp exits non-zero having written nothing.

**Exit codes**: `0` success (stamped or already stamped); `1` validation
failure, containment rejection, or write error.

**observe** records something seen during a run as one new, append-only entry. The
body comes from standard input.

```bash
nightgauge knowledge observe --title <text> \
  [--issue <N>] \
  [--source <resource>]... \
  [--workdir <path>] \
  [--json] < body.md
```

| Flag | Type | Required | Description |
| --- | --- | --- | --- |
| `--title` | string | yes | One-line title; also names the entry. Line breaks become spaces. It needs at least one ASCII letter or digit |
| `--issue` | int | no | Issue the observation was made on; recorded in `related` |
| `--source` | string[] | no | Material it was derived from, with the same rules as `stamp --source`; repeatable |
| `--workdir` | string | no | Workspace root (default: cwd) |
| `--json` | bool | no | Output `id`, `path` and `actor` |

The entry is `.nightgauge/knowledge/observations/<YYYY-MM-DD>[-<issue>]-<slug>.md`,
with the UTC date. It has `type: observation` and `ng.memory_type: episodic`. The slug
is the title in lower case, with spaces and underscores as hyphens and other
punctuation removed, cut to 50 characters. Two similar titles can therefore name the
same entry on one day.

The body must not be empty or larger than 64 KiB, and the title and the body must be
valid UTF-8.

**Actor.** The binary builds `generated.by`, and no flag sets it. When
`NIGHTGAUGE_STAGE` is set it is the actor `stamp --stage` builds, and otherwise
`process:knowledge-observe`. A stage without `NIGHTGAUGE_DISPATCH_MODEL` fails. The
title and the body are stored as text, so frontmatter inside them has no effect.

**Append-only.** An existing entry is never changed. A second write to the same path
fails and names the entry; use a different title. The file is created exclusively, so
only one of two concurrent writes succeeds.

```json
{
  "id": "observations/2026-03-05-42-tests-need-docker.md",
  "path": "/repo/.nightgauge/knowledge/observations/2026-03-05-42-tests-need-docker.md",
  "actor": "process:knowledge-observe"
}
```

`id` is relative to the knowledge root. `path` is absolute when `--workdir` is absolute
or omitted. Inside a git repository a relative `--workdir` gives an absolute path too.

**Exit codes**: `0` when the entry was written; `1` when an input is invalid (nothing is
written), the entry already exists, or the write fails.

**get** prints the body of one knowledge entry, without its frontmatter.

```bash
nightgauge knowledge get <id> [--sources] [--workdir <path>] [--json]
```

| Flag | Type | Required | Description |
| --- | --- | --- | --- |
| `<id>` | string | yes | The `id` on a [recall card](#cards-within-a-token-budget), or the `id` that `observe --json` prints |
| `--sources` | bool | no | Also print the entry's list of `sources`. Frontmatter that does not parse is then an error |
| `--workdir` | string | no | Workspace root (default: cwd) |
| `--json` | bool | no | Output `id`, `body` and, with `--sources`, `sources` (`[]` when the entry has none) |

**Ids.** The id of an entry in this checkout's knowledge base is its path relative to the
knowledge root, such as `features/42-login/decisions.md`. The id of any other entry is its
path relative to the checkout, such as `../platform/.nightgauge/knowledge/glossary/terms.md`,
so it is valid only for the same checkout. A
path relative to the checkout and an absolute path work too, but the knowledge root is
tried first.

**Containment.** The entry must be, after symlinks are evaluated, in the knowledge base of
this checkout, of the shared main checkout, or of a sibling in the workspace config. `get`
is not bound by recall's limit of 200 scanned entries.

In text output `--sources` adds a `Sources:` list after the body, or `Sources: none`.

**Exit codes**: `0` when the entry was printed; `1` when the id does not exist, is not a
knowledge entry, or is outside the knowledge base. A failure prints nothing to standard
output. Success appends a `read` event with the scope `get`.

**record-outcome** appends a structured `## Outcome` Markdown block to the
issue's `decisions.md`, then stamps a `verified` event from `process:retro` and
records `--pr-url` as a source. Idempotent — re-running with the same issue
number is a no-op when the outcome block already exists (detected by the
`**Issue**: #N` marker), and the stamp de-duplicates on the actor.

`decisions.md` is the only target. A missing one is **created** carrying the
frontmatter contract rather than reported as an error: `knowledge prune`
deletes a whole issue directory when nothing in it is substantive, and
`knowledge.enabled: false` means it was never scaffolded — failing there would
lose the outcome, the one durable artifact of the run. When no knowledge
directory is found for the issue, a minimal one is created under
`.nightgauge/knowledge/features/{N}-outcome/`.

```bash
nightgauge knowledge record-outcome \
  --issue N \
  --status complete|partial|failed \
  --duration MINS \
  --tokens N \
  --cost USD \
  [--what-went-well "bullet points or prose"] \
  [--what-didnt "bullet points or prose"] \
  [--lessons-learned "bullet points or prose"] \
  [--pr-url https://…] \
  [--workdir <path>] \
  [--json]
```

| Flag | Type | Required | Description |
| --- | --- | --- | --- |
| `--issue` | int | yes | GitHub issue number (locates knowledge path) |
| `--status` | string | yes | Outcome status: `complete`, `partial`, `failed` |
| `--duration` | int | no | Pipeline duration in minutes |
| `--tokens` | int | no | Total tokens used |
| `--cost` | float | no | Estimated cost in USD |
| `--what-went-well` | string | no | Narrative: what went well (agent-provided) |
| `--what-didnt` | string | no | Narrative: what didn't go well (agent-provided) |
| `--lessons-learned` | string | no | Narrative: lessons learned (agent-provided) |
| `--pr-url` | string | no | URL of the merged PR; recorded as a `sources` entry |
| `--workdir` | string | no | Workspace root (default: cwd) |
| `--json` | bool | no | Output result as JSON |

**Exit codes**: `0` success (outcome appended or idempotent no-op); `1` error
(invalid status, file permission failure, etc.).

**JSON output** (when `--json` is set):

```json
{
  "issue_number": 42,
  "knowledge_path": ".nightgauge/knowledge/features/42-my-feature",
  "target_file": ".nightgauge/knowledge/features/42-my-feature/decisions.md",
  "appended": true,
  "file_created": false,
  "date_recorded": "2026-04-28",
  "status": "complete",
  "duration_mins": 30,
  "tokens": 5000,
  "cost_usd": 1.23
}
```

Consumed by `skills/nightgauge-retro/SKILL.md` Phase 9 to replace ~200
lines of bash/Python procedural logic with a single deterministic call. The
skill owns narrative content (`--what-went-well`, `--what-didnt`,
`--lessons-learned`); the binary owns the deterministic file-append operation.

#### knowledge graduate-candidates

```bash
nightgauge knowledge graduate-candidates <issue> \
  [--workdir <path>] [--min-score N] [--json]
```

Score every ADR block in the per-issue `decisions.md` against a structural +
telemetry rubric and print the ranked subset that meets the threshold.
Strictly read-only — never mutates `decisions.md`. Consumed by
`skills/nightgauge-retro/SKILL.md` Phase 9 to populate the "Graduation
Candidates" section of the retro summary.

| Flag          | Type | Required | Default | Description                                |
| ------------- | ---- | -------- | ------- | ------------------------------------------ |
| `<issue>`     | int  | yes      | —       | GitHub issue number (positional)           |
| `--workdir`   | str  | no       | cwd     | Workspace root                             |
| `--min-score` | int  | no       | 4       | Minimum score to qualify as a candidate    |
| `--json`      | bool | no       | false   | Emit Result as JSON (skips human format)   |

**Scoring rubric** (per AC #3596):

| Signal                                                                 | Score | Reason string          |
| ---------------------------------------------------------------------- | ----- | ---------------------- |
| `recall_hit` events from ≥2 distinct future issues on this `decisions.md` | +3    | `recall_hits:N`        |
| No `packages/`, `internal/`, or `src/` paths in `**Decision**`         | +2    | `general_language`     |
| Contains pattern keyword (`always`, `never`, `MUST`, `every`, `all`, `any service`) | +2    | `pattern_language`     |
| `**Consequences**` filled (>30 non-whitespace chars, no template marker) | +1    | `filled_consequences`  |
| `<!-- graduated-to: ... -->` marker present                            | −2    | `already_graduated`    |
| Title contains `issue`, `#NNNN`, or `this PR`                          | −1    | `issue_specific_title` |

`MUST` is matched case-sensitively (RFC 2119 convention); other keywords are
case-insensitive and word-bounded. Recall-hit attribution is computed at
`decisions.md` file granularity (not per-ADR) because the telemetry event
schema does not carry an ADR anchor — see ADR-001 in the issue #3596
decisions for the rationale and the future-work pointer.

**`suggested_dest` derivation**: tokenize the ADR Title and optional
`**Tags**:` line, score every `docs/*.md` file by how many tokens appear in
its filename (case-folded), and pick the highest score (alphabetical
tie-break). Fallback `docs/KNOWLEDGE_BASE.md` when nothing scores.

**Exit codes**: `0` success (with or without candidates); `1` invalid issue
argument or missing `decisions.md`.

**JSON output**:

```json
{
  "issue": 3596,
  "decisions_path": ".nightgauge/knowledge/features/3596-feature/decisions.md",
  "candidates": [
    {
      "adr_title": "Always parameterize SQL queries",
      "adr_index": 1,
      "score": 8,
      "signals": ["recall_hits:3", "general_language", "pattern_language", "filled_consequences"],
      "suggested_dest": "docs/CODE_STANDARDS.md"
    }
  ]
}
```

Sorted by score desc, then `adr_index` asc. `candidates` is `[]` (never
`null`) when nothing qualifies.

**Telemetry**: emits one `EventStats` event with `Scope: "issue:N"` and
`Path: <decisions-rel-path>` on success — matches the existing pattern from
`knowledge stats` and `knowledge validate` (see ADR-002 in the issue #3596
decisions for why a dedicated `EventGraduateScore` type was deferred).

#### knowledge graduate

```bash
# Auto-mode (default ritual)
nightgauge knowledge graduate <issue> --auto \
  [--adr-index N] [--dry-run] [--all-candidates] \
  [--base <branch>] [--repo owner/name] [--forge github] \
  [--owner <org-or-user>] [--project N] [--owner-type org|user] \
  [--workdir <path>] [--json]

# Manual override (legacy ritual)
nightgauge knowledge graduate <issue> \
  --section <docs-path>#<anchor> --adr ADR-NNN \
  [--workdir <path>] [--json]
```

| Flag               | Type   | Required          | Default                | Description                                                                                                |
| ------------------ | ------ | ----------------- | ---------------------- | ---------------------------------------------------------------------------------------------------------- |
| `<issue>`          | int    | yes               | —                      | GitHub issue number (positional)                                                                           |
| `--auto`           | bool   | no                | `false`                | Run end-to-end graduation (branch + commit + push + PR + labels + project sync)                            |
| `--adr-index`      | int    | no (auto mode)    | 0 (top score)          | Specific ADR index to graduate                                                                             |
| `--dry-run`        | bool   | no                | `false`                | Print planned changes without touching the filesystem or forge                                             |
| `--all-candidates` | bool   | no                | `false`                | Open one PR per qualifying candidate                                                                       |
| `--base`           | string | no                | repo default branch    | Base branch for the graduation PR                                                                          |
| `--section`        | string | yes (manual only) | —                      | Destination docs section, e.g. `docs/ARCHITECTURE.md#sse-pipeline-events`                                  |
| `--adr`            | string | yes (manual only) | —                      | ADR anchor to graduate (e.g. `ADR-001`)                                                                    |
| `--json`           | bool   | no                | `false`                | Emit `AutoGraduateResult` (auto) or `result` (manual) as JSON                                              |
| `--workdir`        | string | no                | cwd                    | Workspace root override                                                                                    |

**Auto-mode behavior**:

1. Calls `graduation.Candidates(issue)` (the same scoring used by
   `knowledge graduate-candidates`).
2. Selects the candidate by `--adr-index`, or the highest-scoring
   candidate; on a tie returns `status: tie_unresolved` (non-zero exit).
3. For each selected candidate:
   1. Reads the source ADR block via `knowledge.ReadADRBlock`.
   2. If the source already carries a `<!-- graduated-to: -->` marker,
      returns `status: already_graduated` and looks up the existing open
      PR via `ListOpenPRsForBranch` for `docs/graduate-<issue>-adr-NNN`.
   3. Derives a destination anchor (`kebab(<title>)`, suffixed `-2`,
      `-3`, … on collision) by scanning existing `## ` headings in the
      destination doc.
   4. Creates `docs/graduate-<issue>-adr-NNN` from `--base`.
   5. Appends the rendered section to the destination doc:
      ```markdown
      ## <ADR title>

      <!-- graduated-from: <decisions.md path>#adr-NNN -->

      <verbatim Decision block>

      _Source: issue #<N>, ADR <title>_
      ```
   6. Writes the source-side marker via `knowledge.WriteBacklink`
      (idempotent).
   7. Commits as `docs(#<N>): graduate <ADR title> to <docs-path>`.
   8. Pushes the branch via `git.Service.PushBranch`.
   9. Creates the PR with the deterministic body (links source ADR,
      destination doc, score, signals, reviewer checklist).
   10. Calls `UpdatePR(Labels: ["type:docs", "priority:medium", "size:S"])`.
       `forge.ErrUnsupported` is non-fatal (warning only).
   11. Adds the PR to the project board and sets
       `Status=Ready` via `Project.AddItem` + `SetSingleSelectField`.

**Exit codes**:

| Code | Meaning                                                                       |
| ---- | ----------------------------------------------------------------------------- |
| 0    | One or more PRs created, or every selected candidate was already graduated     |
| 1    | `no_candidates`, `tie_unresolved`, or one or more candidates errored          |

**JSON output (auto mode, `--json`)**:

```json
{
  "issue": 1234,
  "decisions_path": ".nightgauge/knowledge/features/1234-foo/decisions.md",
  "status": "created",
  "dry_run": false,
  "per_candidate": [
    {
      "adr_index": 1,
      "adr_anchor": "ADR-001",
      "adr_title": "Always validate input at API boundaries",
      "destination_doc": "docs/CODE_STANDARDS.md",
      "destination_anchor": "always-validate-input-at-api-boundaries",
      "branch": "docs/graduate-1234-adr-001",
      "pr_number": 9001,
      "pr_url": "#9001",
      "pr_node_id": "PR_kwDO...",
      "labels_applied": ["type:docs", "priority:medium", "size:S"],
      "board_synced": true,
      "status": "created"
    }
  ]
}
```

For `--dry-run --json`, `status` is `"dry_run"`, `pr_number` and friends
are zero/empty, and `planned_append` contains the rendered Markdown
that would be appended to the destination doc.

**Telemetry**: emits one `EventGraduate` event per processed candidate
with `Mode: "auto"`. Manual mode emits one event with `Mode: "manual"`.
Aggregators that filter by mode can slice automation coverage without
losing the unified graduate count.

#### knowledge recall

Find and rank prior knowledge base decisions by BM25 semantic similarity.

```bash
nightgauge knowledge recall "<query>" \
  [--locations local,cross-repo,workspace] \
  [--limit N | --budget-tokens N] \
  [--as-of <RFC 3339>] \
  [--namespace <path>] \
  [--classification-max <class>] \
  [--update-cache] \
  [--workdir <path>] \
  [--json]
```

| Flag             | Type   | Default                          | Description                                                     |
| ---------------- | ------ | -------------------------------- | --------------------------------------------------------------- |
| `--locations`    | string | `"local,cross-repo,workspace"`   | Comma-separated location filter: `local` (issue-level ADRs and observations), `cross-repo` (sibling repo KB), `workspace` (workspace categories). An unknown location is an error |
| `--limit`        | int    | `10`                             | Maximum results to return                                       |
| `--budget-tokens` | int   | none                             | Print [cards](#cards-within-a-token-budget) that fit this many estimated tokens; at least `300`. Not with `--limit` |
| `--as-of`        | string | now                              | Search what was recorded and valid at this RFC 3339 time |
| `--namespace`    | string | none                             | Search only entries whose `ng.scope` is this path or below it: `a/b` matches `a/b/c` and not `a/bc` |
| `--classification-max` | string | `confidential`             | Highest classification to search: `public`, `internal`, `confidential` or `restricted` |
| `--update-cache` | bool   | `false`                          | Force cache rebuild before querying                             |
| `--workdir`      | string | cwd                              | Workspace root override                                         |
| `--json`         | bool   | `false`                          | Output `RecallResult` as JSON, or the cards with `--budget-tokens` |

**Filters**: an entry that a filter leaves out has no effect on the hits, their scores or
any count. The rules are in
[KNOWLEDGE_BASE.md § Which entries recall returns](KNOWLEDGE_BASE.md#which-entries-recall-returns).
Without filter flags recall searches what holds now, up to `confidential`. The filters apply
with and without `--budget-tokens`. An invalid or empty value is an error. The ranking
weights below always use the entry's present state, also with `--as-of`.

`--as-of` starts at most one more git process, for all repositories together, to read when
entries were committed. It fails when a repository's history cannot be read in full: a
shallow clone, a repository that stores its refs as a reftable, or an error from git.

**Scoring**: BM25 (Okapi BM25, `k1=1.5` `b=0.75` defaults) with:
- **Path boost** (×1.5): when a query term appears as a substring of the document path
- **Tag boost** (+0.5× per match): when a query term exactly matches a frontmatter tag
- **Lifecycle multiplier**: applied last, so the reported `score` is the final ranked score

Only the **body** is tokenised. Frontmatter is metadata: indexing it would put
an actor like `process:retro` and a PR URL's host into every entry retro has
touched, flattening IDF until a query for `retro` matched the whole corpus.

**Lifecycle multiplier**: the base exists to make the next run better than the
last, and feeding planning a deprecated decision or an expired runbook makes it
worse, silently. Factors compose multiplicatively, so "deprecated *and*
expired" ranks below either alone:

| Factor                   | Default | Applies when                                  |
| ------------------------ | ------- | ---------------------------------------------- |
| `human_reviewed`         | 1.25    | Any `verified[].by` starts with `human:`       |
| `machine_confirmed`      | 1.0     | Any `verified[]` entry, none of them human     |
| `unverified`             | 0.85    | `verified` is empty                            |
| `status_draft`           | 0.9     | `status: draft`                                |
| `status_deprecated`      | 0.25    | `status: deprecated`                           |
| `expired`                | 0.5     | `stale_after` is in the past                   |

`status_deprecated` is deliberately non-zero: a deprecated decision is still
the record of what was decided and why it changed, so it ranks last rather than
vanishing. `status: deprecated` alone never removes an entry;
[the filters](KNOWLEDGE_BASE.md#which-entries-recall-returns) do.

**Expiry is evaluated at query time**, not cached. An entry expiring is a clock
event with no file change, and the cache is keyed on mtime — a flag frozen at
index time would stay false forever for every entry indexed before its
`stale_after`.

There is exactly one scoring path: no plain-BM25 mode. Two paths is how a
ranking change ends up applying to one caller and not the other.

**Tie-breaking**: identical scores are broken by lexicographic path order (deterministic).

**Graduated ADR de-duplication**: when a `decisions.md` has a `<!-- graduated-to: docs/path.md -->` marker and the graduation target also appears in results, the source is suppressed. The stable `docs/` location always wins. If the target is below `--limit`, the source appears with `"graduated": true`.

**Cache**: index stored at `<cache home>/recall/<root-key>/index.jsonl` (JSONL), never in the working tree. The cache home is `internal/layout.CacheHome` (ADR-024 § 6): `NIGHTGAUGE_CACHE_HOME`, else `$XDG_CACHE_HOME/nightgauge`, else the OS user cache directory's `nightgauge` (`%LOCALAPPDATA%\nightgauge\cache` on Windows); `<root-key>` is a hash of the canonical checkout root. Directories are created 0700 and no symlink is followed out of the cache home; with no usable cache home the index is rebuilt in memory for the call and nothing is written. The cache is at `cacheVersion: 4`. Version 2 added the lifecycle fields (`trust_tier`, `status`, and the raw `stale_after` stamp), and version 3 the card fields (`title`, `description`, `memory_type`, `lifecycle`, `classification`), and version 4 the filter fields (`scope`, `valid_from`, `valid_to`, `supersedes`, `generated_at`). Commit dates are not cached, because they change with `HEAD` and not with the files. A version bump is load-bearing: without it an existing warm cache with unchanged mtimes loads as valid and every document lacks the new fields forever. Invalidation is by **document set plus per-file mtime**: the cache is rebuilt when a cached file's mtime changes, when a cached file is gone, **and when a document exists on disk that the cache has no entry for**. Full rebuild on `--update-cache` or BM25 parameter change.

The membership half is load-bearing, not belt-and-braces. Validating only the entries the cache already holds answers "did anything I know about change?", which is structurally silent about *additions* — an unindexed file is never stat-ed, so it can never be found stale. A newly scaffolded knowledge document would then stay unreachable until some unrelated indexed file happened to change, and "nothing new was indexed" and "nothing new exists" would share one observable value: zero hits, exit 0. Membership is checked by directory enumeration only — no file reads, no tokenisation — so the warm path keeps the saving it exists for, and `BuildIndex` hands the same enumeration to both the cache validator and the scanner so the two cannot disagree about what belongs in the index.

**BM25 config keys** (in `.nightgauge/config.yaml`):
```yaml
knowledge:
  recall:
    bm25_k1: 1.5   # term frequency saturation (default 1.5)
    bm25_b: 0.75   # document length normalization (default 0.75)
    weights:       # lifecycle multipliers; every field falls back to its default
      human_reviewed: 1.25
      machine_confirmed: 1.0
      unverified: 0.85
      status_draft: 0.9
      status_deprecated: 0.25
      expired: 0.5
```

**JSON output shape** (`RecallResult`):
```json
{
  "query_id": "uuid",
  "query": "BM25 scoring",
  "hits": [
    {
      "rank": 1,
      "score": 4.117,
      "path": ".nightgauge/knowledge/features/42-bm25/decisions.md",
      "kind": "issue",
      "issue_number": 42,
      "tags": ["bm25", "scoring"],
      "snippet": "Use BM25 with k1=1.5 and b=0.75 defaults...",
      "graduated": false,
      "trust_tier": "machine-confirmed",
      "status": "stable",
      "stale": false,
      "lifecycle_multiplier": 1.0
    }
  ],
  "total_hits": 3
}
```

**Telemetry**: emits one `recall` event per query with `query_summary` (truncated to 200 chars), `recall_id` (UUID), and `result_count`. `recall_hit` events are intentionally NOT emitted by the binary — downstream skills emit them when they consume a hit (per the contract in this section).

##### Cards within a token budget

`--budget-tokens N` replaces the output above with one scope card and then one card per
entry, best first. The whole output, final newline included, is never more than N
estimated tokens (bytes divided by 4, rounded down). N below `300` is an error.

```text
scope: locations=local,cross-repo,workspace matching=12 omitted=11
warning: the config could not be loaded; default ranking was used

features/42-login/decisions.md
  title: Decisions: #42 — login
  description: Why login uses PKCE
  memory_type=decision lifecycle=current stale=false trust=human-reviewed classification=internal
```

With `--json` the output is one compact line, shown here with line breaks:

```json
{
  "scope": {
    "locations": ["local", "cross-repo", "workspace"],
    "matching": 12,
    "omitted": 11,
    "warnings": ["the config could not be loaded; default ranking was used"]
  },
  "entries": [
    {
      "id": "features/42-login/decisions.md",
      "title": "Decisions: #42 — login",
      "description": "Why login uses PKCE",
      "memory_type": "decision",
      "lifecycle": "current",
      "stale": false,
      "trust_tier": "human-reviewed",
      "classification": "internal"
    }
  ]
}
```

- **Order and omission.** Whole cards are added in rank order until the next one does not
  fit. `matching` counts the matching entries, and `omitted` those of them without a
  card. Neither counts a graduated source whose target also matched, nor an entry that was
  skipped with a warning.
- **Cutting.** Only the first card is ever cut, and only when it does not fit whole: first
  the description, then the title. A cut value ends in `… [cut]` in text. In JSON it ends
  in `…` and `cut` lists the names of the cut fields. An id is never cut. If the best
  match does not fit even so, which needs an id of many hundred bytes, the command fails
  and names the budget needed.
- **No body text.** The title and the description come from frontmatter only, and an entry
  without them has a card without them. Read an entry with `knowledge get <id>`.
- **Unknown values.** `memory_type`, `lifecycle` and `classification` are the entry's `ng:`
  values with defaults applied. A value outside the contract, or frontmatter that does not
  parse, shows as `unknown`. An entry with an unknown classification counts as `restricted`,
  so it has a card only with `--classification-max restricted`.
- **Warnings** say what the search could not cover: the config did not load, so
  default ranking was used; the workspace config could not be read, so `cross-repo` was not
  searched; the scan limit was reached, which is 200 entries for each sibling repository
  and 200 in total for `workspace`; or matching entries were skipped because `knowledge
  get` would refuse them, such as a symlink out of the knowledge base. When the warnings
  leave no room for a card, one line gives their number instead.
- **Telemetry.** The `recall` event is the same, with `matching` as its `result_count`. The
  cards do not carry its `recall_id`.

---

All subcommands accept `--workdir` to override the workspace root
(default: `cwd`); `scaffold`, `prune`, `index`, `record-outcome`, `stamp`,
`observe`, `get`, `export`, `graduate`, `graduate-candidates`, and `recall` also accept `--json`
for machine-readable output.

#### Knowledge Telemetry

Every knowledge subcommand emits one JSONL event to
`history/knowledge-events.jsonl` in the clone's pipeline state directory at its success
path. Skills and downstream stages can also emit events for operations that
happen outside the binary via `knowledge telemetry record`.

Telemetry is enabled by default wherever `knowledge.enabled` resolves true —
which is everywhere `.nightgauge/config.yaml` does not explicitly set it to
`false` (ADR-020). Opt out with `knowledge.telemetry.enabled: false`. When
`knowledge.enabled` is false the telemetry emitter is forced off regardless of
the nested flag — no surprise files appear in projects that opted out of the
KB.

**Event schema** (one JSON object per line):

| Field           | Type     | Description                                                          |
| --------------- | -------- | -------------------------------------------------------------------- |
| `timestamp`     | string   | RFC3339, UTC                                                         |
| `type`          | string   | One of: `scaffold`, `read`, `write`, `recall`, `recall_hit`, `graduate`, `prune`, `index`, `validate`, `stats` |
| `stage`         | string   | `NIGHTGAUGE_STAGE` env var or `"unknown"`                       |
| `scope`         | string   | `issue:N`, `workspace`, `repo:<topic>`, or the verb: `stamp`, `observe`, `get` (omitempty) |
| `issue_number`  | int      | When scope is `issue:N`, or `observe` with `--issue` (omitempty)     |
| `path`          | string   | Knowledge file path (kept as-is, omitempty)                          |
| `query_summary` | string   | Truncated to 200 chars; `<redacted>` when `NIGHTGAUGE_TELEMETRY_REDACT_QUERIES=1` (omitempty) |
| `recall_id`     | string   | Correlator returned by a recall (omitempty)                          |
| `hit_index`     | int*     | Zero-based index of the recall result used (omitempty)               |
| `result_count`  | int*     | Numeric result count for the operation (omitempty)                   |
| `duration_ms`   | int      | Operation duration in milliseconds (omitempty)                       |
| `status`        | string   | `success` or `failure` (omitempty)                                   |
| `error_kind`    | string   | Error class when status=failure (omitempty)                          |
| `mode`          | string   | Operational mode for events with more than one (e.g. `manual`/`auto` for `graduate`) (omitempty) |

**When each event fires**:

| Event type    | Source                                                                          |
| ------------- | ------------------------------------------------------------------------------- |
| `scaffold`    | `knowledge scaffold`, `knowledge workspace-create`, `knowledge workspace-init`  |
| `read`        | `knowledge render`, `knowledge render-pr-section`, `knowledge get`, ad-hoc skill calls |
| `write`       | `knowledge new`, `knowledge record-outcome`, `knowledge stamp`, `knowledge observe`, ad-hoc skill calls |
| `recall`      | Ad-hoc — emitted by callers wrapping a knowledge recall                          |
| `recall_hit`  | Ad-hoc — caller reports it used result index N (see "Recall hits" below)         |
| `graduate`    | `knowledge graduate`                                                            |
| `prune`       | `knowledge prune`                                                               |
| `index`       | `knowledge index`                                                               |
| `validate`    | `knowledge validate`                                                            |
| `stats`       | `knowledge stats`, `knowledge graduate-candidates`                              |

**Recall hits**: `recall_hit` is NOT emitted by the binary because the binary
returns and exits before the caller decides which results were useful. The
metric `recall_hit_rate` will therefore read 0 until skills opt into
emitting `recall_hit` events (tracked under epic #3590).

```bash
nightgauge knowledge telemetry record \
  --type=<event-type> \
  [--scope=issue:N|workspace|repo:T] \
  [--issue=N] \
  [--path=<file>] \
  [--query=<text>] \
  [--recall-id=<id>] \
  [--hit-index=<N>] \
  [--result-count=<N>] \
  [--duration-ms=<ms>] \
  [--status=success|failure] \
  [--error-kind=<class>] \
  [--stage=<override>] \
  [--workdir=<root>] \
  [--json]
```

**Stats `--stale` flag**: `knowledge stats --stale [--stale-days=30]` joins
the KB tree with telemetry events and lists every `decisions.md` whose last
`read` or `recall_hit` event is older than the threshold (or never).
`--json` returns `{threshold_days: N, stale: [{path, last_read_at?,
days_since_read}]}`. Default threshold is 30 days.

**Pipeline aggregate roll-up**: `nightgauge pipeline aggregate --json`
includes an additive `knowledge` block under the top-level result:

```json
{
  "knowledge": {
    "events_total": 42,
    "by_type":  { "read": 30, "scaffold": 5, "graduate": 2, "recall": 4, "recall_hit": 1 },
    "by_stage": { "feature-dev": { "read": 20 }, "feature-validate": { "recall": 4 } },
    "by_scope": { "issue:42": 10, "workspace": 5 },
    "recall_hit_rate": 0.25
  }
}
```

The schema is additive — existing readers (`stage_metrics`, `runs`,
`recovery`, etc.) are unaffected and the `v` schema version remains `1`
per ADR-006 (issue #3592).

### IPC Server

```bash
NIGHTGAUGE_API_KEY=<key> nightgauge serve [--platform-url <url>]
```

The IPC server exposes all Go binary capabilities to the VSCode extension via
JSON-over-stdio (same pattern as LSP). The extension calls methods by writing
newline-delimited JSON to stdin; responses arrive on stdout.

`ipc.cancel` (`{"method":"ipc.cancel","params":{"id":N}}`) abandons in-flight
request `N`: its handler context is cancelled and no response is written for
it. The cancel itself is answered with `null`, also for an unknown or finished
id. Cancellation is cooperative; a handler that ignores its context finishes.

**Platform namespace IPC methods** (require Go binary started with
`NIGHTGAUGE_API_KEY` or a license key in its environment). The API key is read
from the environment only: there is no `--api-key` flag, because a flag puts
the key on argv, where every local user can read it through `ps` (ADR-024 § 5).

```bash
# Platform connectivity status
{"id":1,"method":"platform.status"}

# Current license features (from cache or community tier)
{"id":2,"method":"platform.license"}

# Validate a license key and bind machine
{"id":3,"method":"platform.validateLicense","params":{"licenseKey":"ng_live_...","machineId":"vscode-install-uuid","hostname":"build-box","platform":"darwin"}}
```

**`machineId` is the RAW per-installation fingerprint, not a hash.** The caller
sends `vscode.env.machineId` (plus `os.hostname()` and `process.platform`); the
daemon derives the wire value itself as `HMAC-SHA256(licenseKey, machineId)`,
hex-encoded, and puts that in the platform's `machineId` request field. Keying
the digest with the license key means the same machine hashes differently under
different licenses, and the raw machine id never leaves the daemon.

**The digest covers the machine id and nothing else; `hostname` and `platform`
travel beside it as cleartext binding context.** The seat identity has to be
exactly as stable as the installation it names, and only the machine id is:
`vscode.env.machineId` is a UUID that survives restarts and updates, and the
daemon's fallback is a UUID persisted under the home directory. A hostname is
not — macOS rewrites `.local` names on a network join, every devcontainer or
Codespaces rebuild mints a fresh random one, and corporate re-imaging renames
en masse — so folding it into the identity would re-bind one installation as a
new machine on every change and burn a pro license's three seats on a single
laptop, locking its owner out precisely because enforcement was switched on.
`process.platform` is stable per install but adds nothing to a UUID while
adding a second way to drift (`win32` here, `runtime.GOOS`'s `windows` on the
daemon's own fallback path), so it stays out as well. The context fields are
still sent, because the account UI needs to show *which* seat is which.

Because the digest is the primary key of a `license_machines` row, its
derivation is a wire contract: change it and every already-bound machine
re-binds as a new seat, so a full license starts rejecting its own owner as
`MACHINE_LIMIT`. `TestMachineInfo_Hash_PinsTheWireDigest` pins the exact bytes
against digests computed outside Go (`openssl dgst -sha256 -hmac`), and
`TestMachineInfo_Hash_IgnoresHostnameAndPlatform` pins the stability
invariant.

The daemon remembers the last identity a caller supplied, so the params-less
`platform.license` method (which has nowhere to source one) re-presents the same
machine rather than a second one. With nothing ever supplied — a headless CLI
daemon — it falls back to this host: `ResolveMachineID()`, `os.Hostname()`,
`runtime.GOOS`. That fallback identifies a real machine but cannot reproduce
`vscode.env.machineId`, so every editor-side caller must pass the fields: an
omitted fingerprint binds a *second* seat for one installation, and before #1334
the handler unmarshalled the three fields and dropped them, so it bound none at
all and the per-tier machine limits (community 1 / pro 3 / team+enterprise
unlimited) were structurally unenforceable.

```bash
# Resolve skill content for a pipeline stage
{"id":4,"method":"platform.resolveSkill","params":{"skillId":"feature-dev","model":"sonnet","complexityScore":5}}

# Submit analytics event (fire-and-forget)
{"id":5,"method":"platform.submitAnalytics","params":{"eventType":"stage.complete","payload":{"stage":"feature-dev"}}}

# Usage dashboard summary
{"id":6,"method":"platform.getUsageSummary"}

# Team members
{"id":7,"method":"platform.getTeamMembers"}

# Create billing portal session URL
{"id":8,"method":"platform.createPortalSession"}

# Platform API health check
{"id":9,"method":"platform.healthCheck"}
```

Both `platform.license` and `platform.validateLicense` return the Go
`platform.LicenseInfo` struct as-is (no shape translation over the wire), and
its `status` field carries one of the following extension-facing values
(#1454):

| `status`        | Meaning                                                                |
| --------------- | ----------------------------------------------------------------------- |
| `active`        | Valid, currently-enforced license.                                      |
| `expired`       | The license's term has ended.                                           |
| `revoked`       | The platform revoked the license.                                      |
| `suspended`     | The license is suspended (e.g. billing failure).                        |
| `machine_limit` | The key is valid, but this machine can't take a seat — the license's machine cap is already full. Distinct from the lifecycle states above: the fix is freeing or adding a seat, not renewing or contacting support. |
| `unreachable`   | Client-side, `platform.validateLicense` only: the platform could not be reached or answered unusably (offline, transport error, 5xx), so the key was neither accepted nor refused (#4130). |
| `""` (empty)    | Unknown — a 4xx with no parseable license error code. |

`platform.requestDeviceKey` (#1883) takes `{accessToken, machineId?,
hostname?, platform?}` and returns `{licenseKey, deviceKeyId, tier,
expiresAt?}`. Its `machineId` on the wire is
`HMAC-SHA256("nightgauge/device-key/v1", machineId)`, not the validate digest:
validate keys its HMAC on a license key, which does not exist yet, and the
value must stay stable because the platform revokes a machine's previous
device key when the same `machineId` asks again. Changing the derivation
strands every issued key; `TestDeviceKeyMachineID_StableAndDistinctFromValidateHash`
pins it. A failure's message leads with its code: `LICENSE_NOT_FOUND`,
`LICENSE_EXPIRED`, `LICENSE_REVOKED`, `LICENSE_MACHINE_LIMIT`,
`RATE_LIMITED`, `UNAUTHORIZED` or `UNAVAILABLE` (a 404 without
`LICENSE_NOT_FOUND`, a transport failure, or a malformed key).

`platform.reloadLicense` (no params) returns `{licensePresent, adopted,
source, bridgeAttached}`: whether the daemon holds a key, whether this call
installed it, where it came from, and whether the Action Center bridge is
active.

#### Per-Operation Identity Resolution

In multi-repo workspaces where different repos use different GitHub identities,
the IPC server auto-resolves the correct `*gh.Client` for each operation based
on the target `(owner, repo)` pair.

**How it works:**

1. The VSCode extension calls `workspace.registerRepo` once per repo during
   workspace initialization, mapping `(owner, repo)` → filesystem path.
2. On each IPC call that includes `owner` and `repo` params, the
   `ClientResolver` loads that repo's `.nightgauge/config.yaml` and
   resolves the token via the standard priority chain (config → GITHUB_TOKEN
   env → gh CLI).
3. Resolved clients are cached by `"owner/repo"` key. Cache entries are
   invalidated on:
   - Config file mtime change (detected on each `Resolve()` call)
   - Token fingerprint change (SHA256[:8] of resolved token)
   - Explicit `Invalidate()` call (triggered on HTTP 401 from GitHub API)
4. When no registry entry exists for `(owner, repo)`, the default server
   client is used (backward compatible).

**Backward compatibility:** If a request includes an explicit `GitHubUser`
field, the legacy `clientForUser()` path is used. The resolver is only
consulted when `GitHubUser` is empty. This is handled by the
`resolveClientForRequest(ctx, githubUser, owner, repo)` helper.

**Register repos:**

```json
{
  "id": 1,
  "method": "workspace.registerRepo",
  "params": { "owner": "nightgauge", "repo": "nightgauge", "path": "/path/to/repo" }
}
```

**Debug logging:** On cache miss, a single log line is emitted:
`IPC ClientResolver: resolved identity for owner/repo (user="username", token=...XXXXXXXX)`

**CLI single-shot path:** The `main.go` → `NewClientFromConfig` path is
unaffected by this change. Per-operation resolution only applies to the
long-running IPC server.

**Platform offline behavior**: When the platform is unreachable, the Go binary
automatically falls back to cached data (license: 7-day grace period, skills:
bundled free tier). All platform IPC methods succeed even offline — they return
degraded/community data rather than errors. The `platform.status` method
indicates the current connectivity mode (`online`, `degraded`, or `offline`).

## Hook Integration

Claude Code hooks remain as thin shell wrappers that run the Go binary:

```bash
#!/bin/bash
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
source "$SCRIPT_DIR/lib/guard.sh" # resolves the binary
exec "$NIGHTGAUGE_BINARY" hook format "$@"
```

`pre-tool-use.sh` reads the binary's answer instead of `exec`ing it, so that a
gate that could not run blocks the call. See
[HOOK_CONTRACT.md](HOOK_CONTRACT.md#the-pretooluse-gate).

This is required because Claude Code's hook system expects shell scripts. All
business logic lives in the compiled Go binary.

## Dependencies

The Go binary eliminates these external runtime dependencies:

| Removed              | Replaced By                                                          |
| -------------------- | -------------------------------------------------------------------- |
| `gh` (GitHub CLI)    | `internal/github/` (native GraphQL + REST)                           |
| `gh label`           | `nightgauge label` (GraphQL — `internal/github/labels.go`)      |
| `gh api .../views`   | `nightgauge project view-*` (REST — `internal/github/views.go`) |
| `jq`                 | `encoding/json` (stdlib)                                             |
| `bash 4.x+`          | Go stdlib                                                            |
| `awk`, `sed`, `date` | Go stdlib                                                            |
| `curl`               | `net/http` (stdlib)                                                  |

Only `git` remains as an external dependency (for worktree/branch operations).

## Error Handling

### IPC Panic Recovery

The IPC server (`internal/ipc/server.go`) is a long-running process that handles
concurrent JSON-RPC requests from the VSCode extension. To prevent a single bad
request from crashing the entire server and losing all active pipeline state,
defer-based panic recovery is applied at two levels:

**1. Per-request handler (`handleRequest`)** — Every incoming request is
dispatched through `handleRequest`, which wraps handler execution in a
`defer/recover`. When a handler panics:

- The panic value and a full stack trace are logged at `WARNING` level.
- An `ipc.panic` event is emitted to VSCode so the extension can log the
  recovery (extension does not need to take any action).
- An `ErrInternal` (`-32603`) JSON-RPC error is returned for the failed request,
  unless `ipc.cancel` abandoned it, in which case nothing is written.
- All other requests continue processing normally.

**2. Main scanner loop (`Run`)** — The outer stdin scanner loop is also wrapped
with a `defer/recover`. A panic here (e.g., in `bufio.Scanner` or JSON
unmarshaling) would otherwise terminate the entire server process.

**Panic logging format:**

```
WARNING: PANIC in IPC handler "method.name" (id=N): <panic value>
Stack trace:
goroutine N [running]:
...
```

**`ipc.panic` event shape:**

```json
{
  "event": "ipc.panic",
  "data": {
    "context": "method.name",
    "message": "<panic value as string>"
  }
}
```

The VSCode extension already handles all RPC errors uniformly; no extension
changes are required when a handler panics.

**Reusable middleware** — `internal/ipc/middleware.go` exposes `recoverPanic`
and `logPanicRecovery` for use in any new IPC entry points added in the future.

### Classification Strategy

The `nightgauge` CLI uses `internal/intelligence/failure.Classifier` to
classify GitHub API errors into actionable categories. The classifier analyzes
error message text and exit codes to determine whether an error is transient,
deterministic, or an auth/permission failure.

| Category        | Examples                          | Retryable | User Action          |
| --------------- | --------------------------------- | --------- | -------------------- |
| `transient`     | Rate limit (429), network timeout | Yes       | Wait and retry       |
| `infra`         | Connection refused, DNS failure   | Yes       | Check connectivity   |
| `permission`    | 401 Unauthorized, 403 Forbidden   | No        | `gh auth login`      |
| `resource`      | Token context length exceeded     | No        | Reduce request scope |
| `deterministic` | Merge conflict, type error        | No        | Fix the root cause   |
| `unknown`       | Unrecognized error text           | —         | Check error details  |

### Retry Guidance Conventions

Key service-call error paths (e.g., `issue view`, `project sync-status`,
`pr merge`) wrap GitHub API errors with the `enrichError()` helper in
`cmd/nightgauge/main.go`. Enriched messages follow these conventions:

- **Transient / infra errors**: append `(transient — wait and retry)` so
  pipeline orchestrators and users know to back off before retrying.
- **Auth errors**: append `(auth error — run: gh auth login, or set
GITHUB_TOKEN)` with the exact remediation command.
- **Other errors**: returned as-is — no annotation added for deterministic or
  unknown failures, to avoid misleading the user.

### Silent Ignore Policy

The `_ =` pattern is permitted only in two situations:

1. **Cobra flag registration** — `_ = cmd.MarkFlagRequired(...)` and
   `_ = cmd.Flags().Set(...)` never return errors when the flag name is a
   compile-time constant that matches a flag registered on the same command.
   Every such site carries the comment:
   `// cobra MarkFlagRequired never errors for known flags`
   or `// cobra flag.Set never errors for known flags`

2. **Best-effort operations** — operations that are explicitly non-fatal by
   design (e.g., log rotation via `os.WriteFile`). Every such site carries an
   explicit comment: `// log rotation is best-effort; failure is non-fatal`

All other `_ =` patterns are considered bugs. The `printJSON()` function writes
to stdout, which can fail if stdout is closed; its errors must be logged via
`fmt.Fprintf(os.Stderr, "warning: failed to encode JSON output: %v\n", err)`
rather than silently discarded.
````
