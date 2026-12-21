# Platform Smoke

`.github/workflows/platform-smoke.yml` runs `scripts/platform-smoke.sh` on
`workflow_dispatch` against the **real** production platform API (#4115). The
platform API answers only credentialed requests, so every probe,
`GET /v1/health` included, sends an `Authorization: Bearer`. Account-scoped
routes get `PLATFORM_SMOKE_API_KEY`; user-scoped routes, which refuse any
account key, get a session token the script signs in for with
`PLATFORM_SMOKE_ACCESS_KEY` (#4290). Both belong to one dedicated test account.
It calls every platform-backed surface the Go daemon talks to, asserting on HTTP status codes, on `GET /v1/health` answering
`status: "ok"`, and — for Health — that the 200 body is a `PipelineHealthScore`
(`compositeScore`, `compositeGrade`, `computedAt`, `periodDays`,
`totalRunsAnalyzed`). A 200 whose body is some other contract still blanks the
VSCode Health tab. No probe is anonymous and none expects a `401`.

**When to run it.** The project keeps no hosted pre-production deployment of
the platform. Pre-release verification is the Docker E2E stack plus smoke tests
against production after each deploy, and this canary is one of those: dispatch
it once a platform deploy is live (#2401). Until #2401 it targeted a hosted
staging deployment that no longer exists.

**There is no schedule.** A daily cron was removed in
[#1087](https://github.com/nightgauge/nightgauge/issues/1087): it failed 9 of 9
scheduled runs (08-20..08-28) at the credential guard because no credential was
provisioned, and because a scheduled run attaches its check-run to `main`'s HEAD
commit, it made the post-merge verification `AGENTS.md` mandates report a
failure against unrelated merges.

**The keys are optional.** A dispatch without the API key makes no request and
says so (see [below](#an-unset-key-skips-the-run)); one without the access key
skips only the user-scoped rows, and says so too.

This exists because every other test tier for the platform integration (unit
tests, the Go/vitest mocks) runs against a stub, and the defect that epic
[nightgauge/nightgauge#741](https://github.com/nightgauge/nightgauge/issues/741)
exists to fix was a disagreement between what we believed the API required and
what it actually required. A stub cannot catch that disagreement; only a real
deployment can. See [nightgauge/nightgauge#754](https://github.com/nightgauge/nightgauge/issues/754)
for the full rationale.

## What it exercises

The probe set, sourced directly from `internal/platform/*.go` (the Go daemon's own platform
client) — not guessed:

| Surface                             | Method + path                  | Source                                               |
| ----------------------------------- | ------------------------------ | ---------------------------------------------------- |
| Agent registration                  | `POST /v1/agents/register`     | `internal/platform/agent_registration.go`            |
| Agent heartbeat                     | `PUT /v1/agents/:id/heartbeat` | `internal/platform/agent_registration.go`            |
| Agent workspace throttles           | `GET /v1/agents/:id/throttles` | `internal/platform/workspace_throttle.go`            |
| Analytics dashboard / usage summary | `GET /v1/analytics/dashboard`  | `internal/platform/analytics.go` (`GetUsageSummary`) |
| Analytics health                    | `GET /v1/analytics/health`     | `internal/platform/analytics.go`                     |
| Analytics runs                      | `GET /v1/analytics/runs`       | `internal/platform/analytics.go`                     |
| Analytics trends                    | `GET /v1/analytics/trends`     | `internal/platform/analytics.go`                     |
| Analytics cost                      | `GET /v1/analytics/cost`       | `internal/platform/analytics.go`                     |
| Audit reports                       | `GET /v1/audit/reports`        | `internal/platform/compliance.go`                    |
| Audit log retention config          | `GET /v1/audit/retention`      | `internal/platform/audit_retention.go`               |
| Audit integrity verification        | `POST /v1/audit/integrity`     | `internal/platform/audit_retention.go`               |
| Attention (Action Center) sync      | `PUT /v1/attention/sync`       | `internal/platform/attention_sync.go`                |

The rows marked **user** authorise a signed-in user, not an account, and refuse
an account's API key with `401` by design: the daemon reaches them with the
session token it holds once someone signs in (`internal/platform/client.go`
`bearer()`). The script gets an equivalent session for the test account by
exchanging `PLATFORM_SMOKE_ACCESS_KEY` once at `POST /v1/auth/access-key`, the
access-key sign-in the mobile app uses, and sends the returned access token on
those rows only. The API key stays on every other row.

| User-scoped (session token) rows                                        |
| ----------------------------------------------------------------------- |
| Analytics health, trends (both metrics) and cost (bare and windowed)    |
| Audit reports, audit log retention config, audit integrity verification |

Any endpoint here that starts accepting an extra parameter, moving to a new
path, or a new platform-backed surface being added to `internal/platform/`
should get a matching row added to `scripts/platform-smoke.sh` — this
table should stay a mirror of that script, not drift from it.

The probe deliberately does **not** call `PUT /v1/audit/retention` (changes
real retention configuration) or `POST /v1/audit/reports` (creates a new
report on every run). It calls only read paths and idempotent-upsert paths
(agent registration upserts by `machine_id`, and by `workspace_key` beside it
when one is sent; attention sync with an empty `requests` array pushes
nothing).

## The one assertion that matters

Any `401` or `403` from any endpoint, the access-key sign-in included, fails the run loudly — a
`::error::` annotation naming the endpoint and status, a non-zero job exit,
and a `FAIL (auth)` row in the job summary. This is not a generic "non-2xx
fails" rule dressed up: it is specifically because a signed-in session
credential answering 401/403 on a user-scoped route is exactly the defect
class this epic exists to catch (see the epic's root-cause writeup for the
original incident). Every other non-2xx status is also a failure, just not
called out with the same urgency.

**Caveat — plan-gated endpoints.** `GET /v1/audit/retention` and
`POST /v1/audit/integrity` are intentionally **enterprise-plan-gated**
on the platform (see `internal/platform/audit_retention.go`): a non-enterprise
account gets a 403 by product design, not by bug. This script does not
special-case that 403 away — the whole point of this canary is that a 403 is
never something to route around silently. **The dedicated test account used
by this workflow must be on a plan tier with access to every surface under
test, including those two**, or they will legitimately and correctly fail
every run. If they start failing and nothing about auth or plan tier changed,
that is real signal, not noise.

## Optional secrets

| Name                        | Kind                  | Purpose                                                                                                                                                                                                                                                                 |
| --------------------------- | --------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `PLATFORM_SMOKE_API_KEY`    | Repository **secret** | An API key for a **dedicated production test account** — never a maintainer's personal credential. It is sent as `Authorization: Bearer` on the account-scoped rows, the shape the Go daemon sends for `NIGHTGAUGE_API_KEY` (`internal/platform/client.go` `bearer()`). |
| `PLATFORM_SMOKE_ACCESS_KEY` | Repository **secret** | An access key for the **same** test account. The script exchanges it once per run for a session and sends that session's access token on the user-scoped rows. Neither the key nor any token it yields is printed.                                                      |

The target is the public API the daemon uses (`DefaultConfig` in
`internal/platform/client.go`), so the workflow needs no base-URL variable. A
local run can point the script elsewhere, at the Docker E2E stack for example,
with `PLATFORM_SMOKE_BASE_URL`.

Set the secret under **Settings → Secrets and variables → Actions**, or via
`gh`:

```bash
gh secret set PLATFORM_SMOKE_API_KEY --repo nightgauge/nightgauge
gh secret set PLATFORM_SMOKE_ACCESS_KEY --repo nightgauge/nightgauge
```

The test account has no interactive sign-in, so its access key is issued by
the platform operator, who pipes it straight into
`gh secret set PLATFORM_SMOKE_ACCESS_KEY` without displaying it.

### An unset key skips the run

`scripts/platform-smoke.sh` checks the key before making any network call.
When it is empty, the script prints a `::notice::` titled "Platform smoke:
probes skipped" naming `PLATFORM_SMOKE_API_KEY`, adds a "Probes skipped." line
to the job summary, makes no request, and exits `0`. The skip is never silent:
a canary that reads as green while proving nothing is worse than none (see
nightgauge/nightgauge#732 and #744), so the notice says exactly what did not
run. A set key runs every probe, and any `401`/`403` fails loudly.

### An unset access key skips the user-scoped rows

With `PLATFORM_SMOKE_API_KEY` set and `PLATFORM_SMOKE_ACCESS_KEY` empty, the
script prints a `::notice::` titled "Platform smoke: user-scoped probes
skipped", sends no sign-in and no user-scoped request, reports each of those
eight rows as `SKIP (PLATFORM_SMOKE_ACCESS_KEY not set)`, and adds a count of
them to the job summary. The account-scoped rows still run and decide the exit
code. A skipped row is never reported as passing.

A set access key that the sign-in refuses (`401`/`403`), or a sign-in that
answers without an access token, fails the run: the sign-in row fails and each
user-scoped row fails as `no session`, because a configured credential that
does not work is a failure, not a skip.

### Rotating `PLATFORM_SMOKE_ACCESS_KEY`

Access keys expire. The platform operator issues a replacement for the test
account before the old one expires (or at once, if it may have been exposed),
revokes the old key, and pipes the new one into
`gh secret set PLATFORM_SMOKE_ACCESS_KEY --repo nightgauge/nightgauge`. Then
dispatch the workflow and confirm the user-scoped rows pass. An expired or
revoked key shows as a `FAIL (auth)` on the access-key sign-in row.

### Rotating `PLATFORM_SMOKE_API_KEY`

When the key is revoked or expires (the workflow starts failing every endpoint
with 401, not just the plan-gated pair above):

1. Sign in to the platform as the dedicated test account (never a
   personal/maintainer account — this credential lives in a shared CI secret).
2. Issue a new API key for that account and revoke the old one.
3. `gh secret set PLATFORM_SMOKE_API_KEY --repo nightgauge/nightgauge`,
   pasting the new key when prompted (or via `--body`, sourced from a local
   environment variable — never a literal on the command line, which would
   land in shell history).
4. `gh workflow run platform-smoke.yml --repo nightgauge/nightgauge` and
   confirm the run goes green before considering the rotation complete.

Rotate on a fixed cadence (align with whatever expiry the platform issues
session JWTs with) and immediately if the token is ever suspected exposed —
treat a suspected leak as compromised the moment it's suspected, per
[standards/security.md](../standards/security.md).

## No credential value reaches the logs

`scripts/platform-smoke.sh` never echoes, prints, or writes the token
into any output it produces — the `call` helper only records the label,
method, path, and HTTP status code. It additionally emits GitHub Actions'
`::add-mask::` workflow command (guarded to real Actions runs via
`GITHUB_ACTIONS=true`, so it never leaks the token into a local test run's own
stdout) as defense in depth on top of the Actions runner's automatic masking
of any value sourced from `secrets.*`.

`scripts/test-platform-smoke.sh` asserts this directly: it runs the
probe against a local mock server with a distinctive fake token, captures
every byte of the script's stdout, stderr, and `$GITHUB_STEP_SUMMARY` output,
and fails the suite if any credential string (the API key, the access key, or
the session and refresh tokens the mock sign-in returns) appears anywhere in
the capture (see the "no credential … appears in stdout/stderr/summary"
cases). Run it with:

```bash
bash scripts/test-platform-smoke.sh
```

## What is verified without a real dispatch, and what is not

The regression suite (`scripts/test-platform-smoke.sh`, run by
`scripts/ci-local.sh`) proves,
against a local mock server:

- Every endpoint in the table above is called, with the right method.
- An all-green run exits `0` and reports "Every probe that ran passed." in the
  step summary.
- A single `401` fails the whole run: non-zero exit, a loud `::error::`
  annotation, and a `FAIL (auth)` summary row.
- A `200` on `GET /v1/analytics/health` whose body is not
  `PipelineHealthScore` (for example the invented `{overall_score,
dimensions}` the Health tab used to decode) fails the run as
  `FAIL (shape)`. Status-only probes stay green through that class of
  defect.
- A `200` on `GET /v1/analytics/runs` carrying the shape the platform's
  **published OpenAPI document** declares (`{items, has_more, next_cursor}`)
  fails the run. The route returns `{runs, nextCursor}` and the platform's own
  route tests assert that, so the document is what drifted. Asserting the
  documented shape here would make the canary agree with the spec and
  disagree with production — the exact failure it exists to catch (#801).
- A `200` on `GET /v1/analytics/trends` carrying the pre-#801 client-side
  belief (`{current, previous, period}`) fails the run. Both trends calls are
  made the way the Trends tab makes them — one per metric, with the documented
  `metric`/`granularity`/`dateFrom`/`dateTo` parameters. The old canary sent
  `?period=week`, a parameter the endpoint does not declare and its
  `.passthrough()` schema silently discarded.

  **Write shape assertions from the platform's route, not from its published
  spec.** Both are hand-authored artifacts and either can drift; only the
  route decides what a client receives.

- A `200` on `GET /v1/audit/reports` carrying the pre-#803 client-side belief
  (`{reports, nextCursor, hasMore}`) fails the run. The route returns a single
  `items` envelope and offers no pagination at all — it takes no parameters and
  answers with the account's newest 50 rows. The old probe sent `?limit=1` and
  asserted status only, so it stayed green while the Compliance tab rendered
  "no reports" for an account that had them.

- A `200` on `POST /v1/audit/integrity` carrying the pre-#822 client-side
  belief (`windowDays`, `message` and `checkedAt` alongside `valid` and
  `checkedCount`) fails the run. The route returns `valid`, `checkedCount` and
  `brokenLinks`, and has never sent the other three.
- Probing the old `/v1/audit/integrity/verify` path fails the run. Until #822
  that is what this script sent, with a `{windowDays: 30}` body the route's
  schema rejects — neither could ever have returned a useful 2xx. Nothing here
  caught it because this workflow had never been dispatched against a real
  deployment with a real credential (see the caveat at the end of this
  section); against the mock, an unmapped path answers an empty `200`, which a
  status-only probe called `PASS`. The shape assertion is what makes it red.

- A missing `PLATFORM_SMOKE_API_KEY` skips the run: the script prints the
  notice and the summary line, makes no request at all, and exits `0`. With the
  key set, every request carries the bearer, and an API health that answers
  `503` fails the run. An unset base URL is not a failure: it means the public
  API.
- Each row gets the right bearer: the session token on the eight user-scoped
  rows, the access key on the sign-in alone (in its header and body), and the
  API key everywhere else. The sign-in runs before the first user-scoped probe.
- A missing `PLATFORM_SMOKE_ACCESS_KEY` skips the eight user-scoped rows with a
  notice, sends no sign-in and no user-scoped request, and the run still exits
  `0`. A refused access key, or a sign-in without an access token, fails the
  run and sends no user-scoped request.
- The workflow is dispatch-only, passes the production test account's API key
  and access key, and names no other deployment.
- The credential is actually sent as the bearer (so masking isn't silently
  hiding a broken auth header) and never appears in the script's own output.

**Not verified by this suite, and not verifiable without a maintainer
supplying the real secret and dispatching the workflow**: that the production
API is reachable, that every endpoint's response _shape_ matches what
`internal/platform/*.go` expects (the mock returns `{}` except for the shapes
asserted above), that the `PLATFORM_SMOKE_ACCESS_KEY` signs in as the same
account as `PLATFORM_SMOKE_API_KEY`, that the `PLATFORM_SMOKE_API_KEY` a maintainer
provisions actually carries the right scopes/role for every route (in
particular the audit endpoints' owner/admin role requirement), and that the
dedicated test account is on the enterprise plan tier the retention/integrity
endpoints require. Do not treat a merged PR implementing this workflow as proof
the canary works — treat it as proof the canary is correctly _wired_. It is
proven only by a green `workflow_dispatch` run against production.
