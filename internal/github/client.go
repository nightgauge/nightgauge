// Package github provides a typed GitHub GraphQL client with rate limiting
// and automatic retry for the nightgauge CLI.
package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/shurcooL/graphql"
	"golang.org/x/oauth2"
	"golang.org/x/time/rate"

	"github.com/nightgauge/nightgauge/internal/configpath"
	"github.com/nightgauge/nightgauge/internal/forge"
)

// ErrRateLimitGated is returned by query/mutate/REST helpers when the
// SharedRateLimitTracker reports a fresh reading whose remaining quota is
// below the configured floor and the rate-limit window has not yet reset.
//
// Callers should treat this as a signal to back off (not retry immediately).
// It is distinct from rate-limit errors returned by the GitHub API: those are
// reactive (we already tried), while this is proactive (we declined to try).
var ErrRateLimitGated = errors.New("github rate limit gated by SharedRateLimitTracker")

// rateLimitFloorEnv is the env var that overrides the default gate threshold.
// Set to a non-negative integer (decimal) to override; invalid values fall
// back to the default.
const rateLimitFloorEnv = "NIGHTGAUGE_GITHUB_RATELIMIT_FLOOR"

// rateLimitNoWaitEnv forces every WithRateLimitWait() call on this process to
// a no-op, so the pre-call gate always fails fast (ErrRateLimitGated)
// regardless of what the caller wired. Set (non-empty) only by test
// harnesses that spawn the real daemon binary — a "verb is registered"
// contract test must never block on GitHub's real reset window (bounded by
// maxFullExhaustionWait, up to 75m) or on the machine's persisted
// <STATE>/rate-limit.json quota state (layout.StateHome). See
// internal/ipc/server_integration_test.go and Issue #1348.
const rateLimitNoWaitEnv = "NIGHTGAUGE_GITHUB_RATELIMIT_NO_WAIT"

// defaultRateLimitFloor is the threshold below which the tracker gate trips
// when no env override is provided. 100 leaves enough budget for a handful
// of operations after gating begins (graceful degradation).
const defaultRateLimitFloor = 100

// rateLimitFloor reads the gate threshold lazily — cheap on every call and
// avoids needing process restarts to retune. Negative or unparseable values
// fall back to the default.
func rateLimitFloor() int {
	v := os.Getenv(rateLimitFloorEnv)
	if v == "" {
		return defaultRateLimitFloor
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < 0 {
		return defaultRateLimitFloor
	}
	return n
}

// Client wraps the GitHub GraphQL API with rate limiting and retry logic.
type Client struct {
	gql        *graphql.Client
	http       *http.Client
	limiter    *rate.Limiter
	mu         sync.Mutex
	graphqlURL string

	// tracker, when non-nil, is consulted before every query/mutate. If a
	// fresh entry exists with remaining < floor, calls return ErrRateLimitGated
	// without dispatching. Headers from every HTTP response are also fed back
	// into the tracker so freshness stays current without a separate probe.
	tracker     *SharedRateLimitTracker
	trackerUser string

	// rateLimitWaitOnGate flips the pre-call gate from fail-fast to
	// wait-for-reset. When false (default), a fresh below-floor reading makes
	// query/mutate/REST return ErrRateLimitGated immediately (the right
	// behavior for dispatch-preflight callers that should skip and try other
	// work). When true, the gate instead WAITS for the reset window — bounded
	// by maxFullExhaustionWait AND the caller's context — then proceeds. Set on
	// in-flight / recovery clients (board move-status, revert-status, pr ops)
	// so a quota dip pauses-and-continues instead of leaving an issue stuck.
	// The per-caller context timeout is the real control: a long-ctx recovery
	// op waits the reset out; a short-ctx call bails fast. Issue #3976.
	rateLimitWaitOnGate bool

	// gateLogger is used for the one-line "gated" decision log. Tests
	// override this to capture log output deterministically. nil → use the
	// default log package.
	gateLogger func(format string, args ...interface{})

	// gateJitterMax bounds the random extra sleep added to a gated wait
	// (uniform in [0, gateJitterMax)); zero means defaultGateJitterMax.
	// gateRand supplies the uniform variate (nil → math/rand/v2). gateGovernor
	// paces the release (nil → the process-wide governor). Tests inject all
	// three; production leaves them nil/zero.
	gateJitterMax time.Duration
	gateRand      func() float64
	gateGovernor  *gateReleaseGovernor

	// cond is the conditional-GET store condGet revalidates against, and
	// identity the token-derived half of its key (see condstore.go). Set at
	// construction; WithConditionalStore replaces both.
	cond     *ConditionalStore
	identity string

	// src is the credential the transport authenticates with; BearerToken
	// reads it.
	src oauth2.TokenSource

	// app is the GitHub App this client authenticates as, nil for a user
	// token (#1955). An installation has no GET /user; getCurrentUserLogin
	// answers from it instead.
	app *AppCredentials
	// appSrc is the App client's token source, reset by ResetAppToken.
	appSrc *appReuseSource

	// ledgerIdentity labels whose rate-limit bucket this client spends, for
	// the API ledger (#2087): "app:<slug>", "user:<login>", or "" (read as
	// "unknown"). Set from the resolved credential's owner, never the token;
	// a user label is also learned the first time GET /user answers.
	ledgerIdentity atomicString

	// restProjects404 remembers, per board, until when its REST projects
	// endpoints are skipped after a 404 (board_rest.go).
	restProjects404 map[string]time.Time
	// projectLists memoises each owner's REST project list briefly, so the
	// change probes of several boards in one burst share one request.
	projectLists map[string]projectListMemo
}

// defaultGateJitterMax is the spread added to every gated wait. Every process
// on a machine reads the same shared tracker file, so without it they all
// compute the same release instant and re-fire in lockstep the moment a fresh
// window opens — which is how a full window was drained in ten minutes on
// 2026-09-03. Thirty seconds is small next to a 60-minute window and large
// next to the sub-second scheduler skew between processes.
const defaultGateJitterMax = 30 * time.Second

// defaultGateReleaseInterval is the shortest gap between two gated callers
// leaving the gate inside one process: a burst of N sleepers spreads over at
// least (N-1) intervals instead of re-firing as one.
const defaultGateReleaseInterval = time.Second

// gateReleaseGovernor paces the callers leaving the rate-limit gate. It is a
// pacer, not a bucket: each release claims the next free slot at least
// `interval` after the previous one, so a burst spreads over time instead of
// landing on the fresh window at once. It also counts the callers queued
// behind the gate so the opening can be logged once per gating episode.
type gateReleaseGovernor struct {
	interval time.Duration

	mu          sync.Mutex
	nextRelease time.Time
	queued      int
	open        bool
}

func newGateReleaseGovernor(interval time.Duration) *gateReleaseGovernor {
	if interval <= 0 {
		interval = defaultGateReleaseInterval
	}
	return &gateReleaseGovernor{interval: interval}
}

// processGateGovernor is shared by every Client in the process; the tracker
// file is machine-wide, so every client in a process is gated together.
var processGateGovernor = newGateReleaseGovernor(defaultGateReleaseInterval)

// enqueue records one more caller sleeping behind the gate.
func (g *gateReleaseGovernor) enqueue() {
	g.mu.Lock()
	g.queued++
	g.mu.Unlock()
}

// dequeue records a caller that stopped waiting (released or cancelled). When
// the last one leaves the episode is over, so the next opening logs again.
func (g *gateReleaseGovernor) dequeue() {
	g.mu.Lock()
	g.queued--
	if g.queued <= 0 {
		g.queued = 0
		g.open = false
	}
	g.mu.Unlock()
}

// release claims the next slot and sleeps until it, bounded by ctx. The first
// caller through after a gating episode logs the opening with the number of
// callers still queued behind it.
func (g *gateReleaseGovernor) release(ctx context.Context, logger func(string, ...interface{})) error {
	now := time.Now()
	g.mu.Lock()
	if !g.open {
		g.open = true
		logger("github: rate limit gate opened — %d caller(s) queued, releasing at most one per %s",
			g.queued, g.interval)
	}
	slot := g.nextRelease
	if slot.Before(now) {
		slot = now
	}
	g.nextRelease = slot.Add(g.interval)
	g.mu.Unlock()
	wait := slot.Sub(now)
	if wait <= 0 {
		return nil
	}
	select {
	case <-time.After(wait):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// gateJitter returns the random extra sleep for one gated wait.
func (c *Client) gateJitter() time.Duration {
	c.mu.Lock()
	ceiling, r := c.gateJitterMax, c.gateRand
	c.mu.Unlock()
	if ceiling <= 0 {
		ceiling = defaultGateJitterMax
	}
	if r == nil {
		r = rand.Float64
	}
	return time.Duration(r() * float64(ceiling))
}

// governor returns the release governor this client pays: its own when a
// test injected one, else the process-wide one.
func (c *Client) governor() *gateReleaseGovernor {
	c.mu.Lock()
	g := c.gateGovernor
	c.mu.Unlock()
	if g == nil {
		return processGateGovernor
	}
	return g
}

// TokenResolver is the interface for config-based token resolution.
// Accepts any type that has a ResolveToken method matching this signature.
type TokenResolver interface {
	ResolveToken(owner string) (string, error)
	// SuppressGHWarning returns true when the user has opted out of the
	// deprecation warning emitted on gh CLI fallback.
	SuppressGHWarning() bool
}

// GitHubUserResolver is optionally implemented by a TokenResolver to expose the
// configured gh CLI user (config `github_user` / `github_auth.users[owner]`).
// When present, the gh CLI fallback resolves the token for THAT user via
// `gh auth token --user <user>` rather than whichever account happens to be
// active. This keeps token resolution deterministic and tied to configuration —
// we never silently use the currently logged-in gh account for API calls.
type GitHubUserResolver interface {
	ResolveGitHubUser() string
}

// OwnerGitHubUserResolver is the owner-parameterized form of GitHubUserResolver
// (config implements it via ResolveGitHubUserForOwner). When a resolver exposes
// it, token resolution scopes the gh CLI user to the PASSED owner so a cross-org
// target (e.g. Acme-Community → acmebot) resolves the right
// identity even when the workspace root owner differs (#4068). Preferred over
// the zero-arg GitHubUserResolver when both are implemented.
type OwnerGitHubUserResolver interface {
	ResolveGitHubUserForOwner(owner string) string
}

// configuredGitHubUser returns the configured gh CLI user for the given owner.
// When the resolver is owner-aware (OwnerGitHubUserResolver) its result is
// authoritative for THIS owner: an empty string means "no identity configured
// for this owner" and we must NOT fall back to the zero-arg resolver, which
// resolves the WORKSPACE owner's user and would leak that identity onto an
// unmapped cross-org target (#4068). The zero-arg GitHubUserResolver is consulted
// only for resolvers that do not implement the owner-aware form. A nil resolver
// (or one implementing neither) yields "".
//
// Under CI it yields "" (ADR-024 § 5): github_user can come from the committed
// repository tier, so honouring it there would let a pull request select any
// identity gh has stored on a shared runner. A CI job's identity is the token
// in its environment.
func configuredGitHubUser(cfg TokenResolver, owner string) string {
	if ciHost() {
		return ""
	}
	if ur, ok := cfg.(OwnerGitHubUserResolver); ok {
		return ur.ResolveGitHubUserForOwner(owner)
	}
	if ur, ok := cfg.(GitHubUserResolver); ok {
		return ur.ResolveGitHubUser()
	}
	return ""
}

// execGHAuthToken obtains a token from the default gh CLI user.
// Replaced in tests to avoid spawning real processes.
var execGHAuthToken = func() (string, error) {
	return ghAuthToken(context.Background(), "")
}

// execGHAuthTokenForUser obtains a token from gh CLI for a specific user.
// Replaced in tests to avoid spawning real processes.
//
// The child process runs with ambient GH_TOKEN/GITHUB_TOKEN stripped from its
// environment. gh's token resolution order is GH_TOKEN > GITHUB_TOKEN > keyring,
// so an ambient (wrong-user) env token would otherwise shadow the keyring entry
// and `gh auth token --user acmebot` would return the ambient token —
// silently the wrong identity. Stripping the env forces gh to read THAT user's
// keyring entry, which is the whole point of scoping by --user (#4068).
var execGHAuthTokenForUser = func(user string) (string, error) {
	return ghAuthToken(context.Background(), user)
}

// ghAuthTokenWaitDelay bounds how long ghAuthToken waits for gh's output
// pipes once gh has exited or ctx has ended, so a process gh leaves holding
// them cannot hold the caller.
const ghAuthTokenWaitDelay = 2 * time.Second

// ghAuthToken runs `gh auth token`, for user when it is not empty, under ctx:
// gh is killed when ctx ends. For a user, ambient GH_TOKEN and GITHUB_TOKEN
// are stripped from gh's environment (execGHAuthTokenForUser).
func ghAuthToken(ctx context.Context, user string) (string, error) {
	args := []string{"auth", "token"}
	label := "gh auth token"
	if user != "" {
		args = append(args, "--user", user)
		label += " --user " + user
	}
	cmd := exec.CommandContext(ctx, "gh", args...)
	if user != "" {
		cmd.Env = envWithout(os.Environ(), "GH_TOKEN", "GITHUB_TOKEN")
	}
	cmd.WaitDelay = ghAuthTokenWaitDelay
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("%s: %w", label, err)
	}
	tok := strings.TrimSpace(string(out))
	if tok == "" {
		return "", fmt.Errorf("%s: empty output", label)
	}
	return tok, nil
}

// envWithout returns a copy of env with every entry whose name matches one of
// keys removed (case-sensitive, matching os/exec semantics on POSIX). Used to
// strip ambient GH_TOKEN/GITHUB_TOKEN before shelling out to gh so the child
// reads the keyring entry for a specific --user rather than the ambient token.
func envWithout(env []string, keys ...string) []string {
	if len(keys) == 0 {
		return env
	}
	drop := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		drop[k] = struct{}{}
	}
	out := make([]string, 0, len(env))
	for _, kv := range env {
		name := kv
		if i := strings.IndexByte(kv, '='); i >= 0 {
			name = kv[:i]
		}
		if _, skip := drop[name]; skip {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// withMachineTracker attaches the machine-wide shared rate-limit tracker to a
// client built for a one-shot process.
//
// Until this existed, WithRateLimitTracker was called in exactly three places,
// all inside internal/ipc — so the gate was a DAEMON-ONLY mechanism. Every CLI
// invocation (`nightgauge run` and the whole six-stage pipeline, the post-merge
// hooks, issue route, pr_stage) built a client with a nil tracker, and a nil
// tracker makes headroomGate.resetWait return at its first line: never gated,
// and never writing a reading back. That is why the machine's tracker file sat
// unwritten for 7h44m on 2026-09-21 while thousands of calls went out, and why
// the pipeline only ever discovered exhaustion by taking a 403 from GitHub.
//
// WithRateLimitWait matches the daemon's choice (internal/ipc/server.go): a
// one-shot that is out of budget should wait for the window — bounded by
// maxFullExhaustionWait and the caller's context — rather than hard-fail an
// issue that is mid-flight. The user key is empty, which collapses to
// "default"; GetBudget reconciles that against whatever key the daemon writes,
// since the same reset second is the same account.
//
// Best-effort: an unresolvable tracker path leaves the client exactly as it
// was, because failing to build a client over a missing cache file would be a
// worse outcome than an ungated call.
func withMachineTracker(c *Client) *Client {
	if c == nil {
		return c
	}
	path, err := DefaultSharedTrackerPath()
	if err != nil {
		return c
	}
	return c.WithRateLimitTracker(NewSharedRateLimitTracker(path), "").WithRateLimitWait()
}

// NewClient creates a GitHub GraphQL client using the GITHUB_TOKEN env var.
func NewClient() (*Client, error) {
	token := os.Getenv("GITHUB_TOKEN")
	if token == "" {
		return nil, fmt.Errorf("GITHUB_TOKEN environment variable is required")
	}
	return withMachineTracker(NewClientWithToken(token)), nil
}

// NewClientFromConfig creates a GitHub GraphQL client using the resolution
// priority chain:
//  1. cliToken if non-empty — a token the caller already holds. No command
//     passes one from argv: the root --token flag was removed (ADR-024 § 5,
//     #2031); on a CI host GITHUB_TOKEN / GH_TOKEN come next, ahead of config
//  2. cfg.ResolveToken(owner) — per-project or per-org config token
//     3a. When a github_user is configured: the github_user-scoped token
//     (gh auth token --user, ambient env stripped) — authoritative over
//     ambient GITHUB_TOKEN so a repo declaring only github_user acts as that
//     identity, never the ambient (wrong-user) env token (#4068).
//     3b. When NO github_user is configured: GITHUB_TOKEN env var, then the
//     default gh account — the single-identity / CI path is unchanged.
//
// A deprecation warning is emitted to stderr when the gh CLI fallback is used.
// Suppress it by setting github_auth.suppress_gh_warning: true in config.
//
// Never logs the token value; only env:VAR_NAME references appear in logs.
func NewClientFromConfig(cfg TokenResolver, owner string, cliToken string) (*Client, error) {
	// 1. CLI flag override.
	if cliToken != "" {
		return withMachineTracker(NewClientWithToken(cliToken)), nil
	}
	return newClientFromChain(cfg, owner, execGHAuthTokenForUser, execGHAuthToken)
}

// NewClientFromConfigContext is NewClientFromConfig with no cliToken and
// every gh CLI call it makes run under ctx, so the gh fallback cannot hold the
// caller past ctx's deadline. The tiers and the identity rules are
// NewClientFromConfig's.
func NewClientFromConfigContext(ctx context.Context, cfg TokenResolver, owner string) (*Client, error) {
	return newClientFromChain(cfg, owner,
		func(user string) (string, error) { return ghAuthToken(ctx, user) },
		func() (string, error) { return ghAuthToken(ctx, "") })
}

// newClientFromChain is tiers 2 and 3 of NewClientFromConfig, resolving a gh
// CLI token through forUser and byDefault.
func newClientFromChain(cfg TokenResolver, owner string, forUser func(string) (string, error), byDefault func() (string, error)) (*Client, error) {
	// CI: the job's environment first, ahead of any token left on disk.
	if tok := ciEnvironmentToken(); tok != "" {
		return NewClientWithToken(tok), nil
	}

	// A configured GitHub App is preferred over every personal token: its
	// installation has its own rate-limit bucket (#1955).
	if c := appClient(cfg, owner); c != nil {
		return c, nil
	}

	// 2. Config-based token (per-project or per-org).
	if cfg != nil {
		tok, err := cfg.ResolveToken(owner)
		if err != nil {
			// Log as warning only — fall through to next tier.
			fmt.Fprintf(os.Stderr, "warning: config token resolution failed: %v\n", err)
		} else if tok != "" {
			return withMachineTracker(NewClientWithToken(tok)), nil
		}
	}

	// 3a. Configured github_user → the user-scoped token is authoritative over
	// ambient GITHUB_TOKEN. The repo declared a specific identity; we must act
	// as it regardless of whatever ambient token the runner injected.
	if user := configuredGitHubUser(cfg, owner); user != "" {
		warnGHFallback(cfg)
		tok, err := forUser(user)
		if err != nil {
			return nil, fmt.Errorf("no GitHub token available for configured github_user %q (tried config and gh auth token --user; ambient GITHUB_TOKEN is intentionally NOT used for a configured identity): %w", user, err)
		}
		return withMachineTracker(NewClientWithToken(tok).WithLedgerIdentity(UserLedgerIdentity(user))), nil
	}

	// 3b. No github_user configured — ambient GITHUB_TOKEN env var first.
	if envTok := os.Getenv("GITHUB_TOKEN"); envTok != "" {
		return NewClientWithToken(envTok), nil
	}

	// 3c. No github_user, no env token — fall back to the default gh account.
	warnGHFallback(cfg)
	tok, err := byDefault()
	if err != nil {
		return nil, fmt.Errorf("no GitHub token available (tried config, GITHUB_TOKEN env, and gh CLI): %w", err)
	}
	return withMachineTracker(NewClientWithToken(tok)), nil
}

// warnGHFallback emits the gh CLI deprecation warning to stderr unless the
// resolver opted out via github_auth.suppress_gh_warning.
func warnGHFallback(cfg TokenResolver) {
	if cfg != nil && cfg.SuppressGHWarning() {
		return
	}
	fmt.Fprint(os.Stderr, ghFallbackWarning())
}

// ghFallbackWarning is the gh CLI fallback notice. It names the machine-tier
// file the loader reads, and the env: form, because a bare "config.yaml"
// steered operators to the committed project file, where a pasted token is
// pushed to every clone (#2023). The loader refuses a plaintext token there.
func ghFallbackWarning() string {
	machine := "the machine-tier config file"
	if p, err := configpath.MachineConfigPath(); err == nil && p != "" {
		machine = p
	}
	return "warning: Using gh CLI for token resolution — for reliable multi-org support set " +
		"github_auth.token (or github_auth.tokens.<owner>) in " + machine +
		", or reference an environment variable from any tier with `token: env:VAR_NAME`\n"
}

// ciHost reports `CI=true` (any case) or `CI=1`, matching config.CIHost,
// which this package cannot import: NIGHTGAUGE_HOST_CI, which a stage sets to
// the operator's own value, wins over the stage's forced `CI=true` (#2514).
func ciHost() bool {
	ci := strings.TrimSpace(os.Getenv("NIGHTGAUGE_HOST_CI"))
	if ci == "" {
		ci = strings.TrimSpace(os.Getenv("CI"))
	}
	return strings.EqualFold(ci, "true") || ci == "1"
}

// ciEnvironmentToken is the CI rule of ADR-024 § 5: when `CI=true`,
// credentials resolve from the environment first, so a token a previous job
// left in the machine-tier file or in gh's store cannot shadow the one this
// job was given. GITHUB_TOKEN, then GH_TOKEN, with no exception; it returns ""
// off CI or when neither is set.
func ciEnvironmentToken() string {
	if !ciHost() {
		return ""
	}
	for _, name := range []string{"GITHUB_TOKEN", "GH_TOKEN"} {
		if tok := strings.TrimSpace(os.Getenv(name)); tok != "" {
			return tok
		}
	}
	return ""
}

// ResolveTokenChain resolves the GitHub token using the same priority chain
// as NewClientFromConfig (skipping the cliToken tier):
//  1. cfg.ResolveToken(owner) — per-project or per-org config token
//     2a. When a github_user is configured: the github_user-scoped token
//     (gh auth token --user, ambient env stripped) — authoritative over the
//     ambient GITHUB_TOKEN env var (#4068).
//     2b. When NO github_user is configured: GITHUB_TOKEN env var, then the
//     default gh account.
//
// The returned token can be fingerprinted without creating a client.
// Returns empty string and error if no token is found.
func ResolveTokenChain(cfg TokenResolver, owner string) (string, error) {
	_, tok, err := ResolveTokenSource(cfg, owner)
	return tok, err
}

// ResolveTokenSource is ResolveTokenChain for a holder that outlives one
// token. When the chain resolves to owner's GitHub App it also returns a
// source that re-mints the installation token before it expires; the string
// is that source's first token. Every other tier is a long-lived token, so
// the source is nil and the string is the credential (#2578).
//
// A forge.Config carrying the source authenticates as the App for as long as
// the holder lives. One carrying only the string stops working within the
// hour, which is what the serve daemon's cached sweep routers did.
func ResolveTokenSource(cfg TokenResolver, owner string) (oauth2.TokenSource, string, error) {
	if tok := ciEnvironmentToken(); tok != "" {
		return nil, tok, nil
	}
	if creds := usableApp(cfg, owner); creds != nil {
		tok, err := appInstallationToken(context.Background(), creds, time.Now)
		if err == nil {
			return newAppReuseSource(tok, creds), tok.AccessToken, nil
		}
		warnAppFallback(creds, err)
	}
	tok, err := resolvePersonalToken(cfg, owner)
	return nil, tok, err
}

// resolvePersonalToken is the chain below the App tier.
func resolvePersonalToken(cfg TokenResolver, owner string) (string, error) {
	if cfg != nil {
		tok, err := cfg.ResolveToken(owner)
		if err == nil && tok != "" {
			return tok, nil
		}
	}
	// Configured github_user → user-scoped token wins over ambient env so the
	// configured per-repo identity is authoritative (gh auth token --user runs
	// with ambient GH_TOKEN/GITHUB_TOKEN stripped). Repos with no github_user
	// keep the ambient-env-first single-identity / CI path below.
	if user := configuredGitHubUser(cfg, owner); user != "" {
		return execGHAuthTokenForUser(user)
	}
	if envTok := os.Getenv("GITHUB_TOKEN"); envTok != "" {
		return envTok, nil
	}
	return execGHAuthToken()
}

// NewClientWithToken creates a GitHub GraphQL client with the given token.
func NewClientWithToken(token string) *Client {
	return newClientWithSource(oauth2.StaticTokenSource(&oauth2.Token{AccessToken: token}), tokenIdentity(token))
}

func newClientWithSource(src oauth2.TokenSource, identity string) *Client {
	c := &Client{
		http:       oauth2.NewClient(context.Background(), src),
		limiter:    rate.NewLimiter(rate.Every(time.Second), 5), // 5 req/s
		graphqlURL: "https://api.github.com/graphql",
		identity:   identity,
		src:        src,
	}
	c.adoptProcessConditionalStore()
	c.installHeaderInterceptor()
	c.gql = graphql.NewClient(c.graphqlURL, c.http)
	return c
}

// WithLedgerIdentity labels the rate-limit bucket this client spends for the
// API ledger. label must come from UserLedgerIdentity; an empty label leaves
// the client reading as "unknown".
func (c *Client) WithLedgerIdentity(label string) *Client {
	if c != nil && label != "" {
		c.ledgerIdentity.Store(label)
	}
	return c
}

// appClient returns a client authenticated as owner's GitHub App, or nil when
// none is configured or it cannot mint a token — in which case the chain
// continues with the personal tiers and says so on stderr (#1955).
//
// The first token is minted eagerly so a broken App falls back here rather
// than failing the first request. The client then re-mints through
// appTokenSource, so a daemon outliving the one-hour token keeps working. Its
// rate-limit tracker slot and conditional-GET identity are the installation's,
// never the user's: the two buckets are separate and must not be mixed.
func appClient(cfg TokenResolver, owner string) *Client {
	creds := usableApp(cfg, owner)
	if creds == nil {
		return nil
	}
	c, err := newAppClient(context.Background(), creds)
	if err != nil {
		warnAppFallback(creds, err)
		return nil
	}
	return c
}

// newAppClient mints the installation's first token and returns the client
// that authenticates as it, or the minting error.
func newAppClient(ctx context.Context, creds *AppCredentials) (*Client, error) {
	first, err := appInstallationToken(ctx, creds, time.Now)
	if err != nil {
		return nil, err
	}
	return newAppClientFromSource(newAppReuseSource(first, creds)), nil
}

// newAppClientFromSource is the client that authenticates through src as its
// installation. It is the one constructor for an App client, so a client the
// forge adapter builds from a router's shared source keeps the installation's
// rate-limit slot, conditional-GET identity and ledger label, exactly as
// appClient's does.
func newAppClientFromSource(src *appReuseSource) *Client {
	creds := src.creds
	slot := "app:" + strconv.FormatInt(creds.InstallationID, 10)
	c := newClientWithSource(src, slot)
	c.app = creds
	c.appSrc = src
	c.ledgerIdentity.Store(appLedgerIdentity(creds))
	if path, err := DefaultSharedTrackerPath(); err == nil {
		c = c.WithRateLimitTracker(NewSharedRateLimitTracker(path), slot).WithRateLimitWait()
	}
	return c
}

// usableApp is resolveApp with a configuration error reported and treated as
// "no App": an unreadable key must not stop the personal tiers from working.
func usableApp(cfg TokenResolver, owner string) *AppCredentials {
	creds, err := resolveApp(cfg, owner)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: github_auth.app is configured but unusable, using the personal token chain: %v\n", err)
		return nil
	}
	return creds
}

func warnAppFallback(creds *AppCredentials, err error) {
	fmt.Fprintf(os.Stderr, "warning: %s could not mint a token, using the personal token chain: %v\n", creds, err)
}

// App reports the GitHub App this client authenticates as, nil for a user
// token.
func (c *Client) App() *AppCredentials {
	if c == nil {
		return nil
	}
	return c.app
}

// BearerToken returns the credential this client authenticates with, for the
// one kind of request its transport cannot make: a download whose redirect
// must not carry it (the Actions artifact zip, #3477). Callers never log it.
func (c *Client) BearerToken() (string, error) {
	if c == nil || c.src == nil {
		return "", errors.New("the GitHub client holds no credential")
	}
	tok, err := c.src.Token()
	if err != nil {
		return "", fmt.Errorf("read the client's credential: %w", err)
	}
	return tok.AccessToken, nil
}

// ResetAppToken drops the installation token this client holds in memory, so
// its next request re-mints (or re-reads the cache). A no-op for a user token.
// Callers pair it with SyncAppTokenPermissions after the installation's
// permissions changed (#2094).
func (c *Client) ResetAppToken() {
	if c == nil || c.appSrc == nil {
		return
	}
	c.appSrc.reset()
}

// NewClientWithURL creates a GitHub GraphQL client pointing at the given URL.
// Use in tests only to inject a mock server URL.
func NewClientWithURL(token, graphqlURL string) *Client {
	src := oauth2.StaticTokenSource(&oauth2.Token{AccessToken: token})
	httpClient := oauth2.NewClient(context.Background(), src)
	c := &Client{
		http:       httpClient,
		limiter:    rate.NewLimiter(rate.Every(time.Second), 5),
		graphqlURL: graphqlURL,
		identity:   tokenIdentity(token),
		src:        src,
		cond:       NewConditionalStore(""),
	}
	c.installHeaderInterceptor()
	c.gql = graphql.NewClient(c.graphqlURL, c.http)
	return c
}

// NewClientWithHTTPClient creates a client for api.github.com over a
// caller-supplied http.Client. Use in tests only: the transport routes
// requests to a mock server, or fails them, without touching any global.
func NewClientWithHTTPClient(httpClient *http.Client) *Client {
	c := &Client{
		http:       httpClient,
		limiter:    rate.NewLimiter(rate.Every(time.Second), 5),
		graphqlURL: "https://api.github.com/graphql",
		cond:       NewConditionalStore(""),
	}
	c.installHeaderInterceptor()
	c.gql = graphql.NewClient(c.graphqlURL, c.http)
	return c
}

// adoptProcessConditionalStore points the client at the process-wide store
// when one is installed (the serve daemon), else at a private memory store.
func (c *Client) adoptProcessConditionalStore() {
	if s := processCondStore.Load(); s != nil {
		c.cond = s
		return
	}
	c.cond = NewConditionalStore("")
}

// WithConditionalStore replaces the client's conditional-GET store and the
// identity its entries are keyed under. Tests use it to model a daemon
// restart: a NEW client over the SAME store and identity.
func (c *Client) WithConditionalStore(store *ConditionalStore, identity string) *Client {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cond = store
	c.identity = identity
	return c
}

// CacheIdentity is the token-derived identity this client's cached answers
// are keyed under. Caches above the client (boardcache) key by it too, so a
// snapshot read with one token is never served to a caller holding another.
func (c *Client) CacheIdentity() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.identity
}

// WithRateLimitTracker attaches a SharedRateLimitTracker to the client so that
// (a) every query/mutate consults it before dispatching, returning
// ErrRateLimitGated when remaining < floor and we're inside the reset window,
// and (b) X-RateLimit-* headers from every HTTP response are fed back into
// the tracker. The user key partitions tracker entries — pass the same
// identifier across processes that share the same GitHub token.
//
// Returns the client for fluent chaining. Pass a nil tracker to detach.
func (c *Client) WithRateLimitTracker(tracker *SharedRateLimitTracker, user string) *Client {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.tracker = tracker
	c.trackerUser = user
	return c
}

// WithRateLimitWait flips the pre-call rate-limit gate from fail-fast to
// wait-for-reset on this client (see rateLimitWaitOnGate). Use it on clients
// that run in-flight / recovery operations which must eventually succeed —
// board move-status, revert-status, PR create/merge — so a quota dip pauses and
// continues rather than hard-failing and leaving an issue stuck. Dispatch /
// preflight clients should NOT enable it (they want to skip and try other
// work). The wait is always bounded by the caller's context. Issue #3976.
//
// Returns the client for fluent chaining.
func (c *Client) WithRateLimitWait() *Client {
	if os.Getenv(rateLimitNoWaitEnv) != "" {
		return c
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.rateLimitWaitOnGate = true
	return c
}

// RateLimitTracker returns the attached SharedRateLimitTracker, or nil when
// none is attached. Exported for tests that need to verify wiring across
// package boundaries (e.g. internal/ipc verifying server / resolver wired
// the tracker per Issue #3417).
func (c *Client) RateLimitTracker() *SharedRateLimitTracker {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.tracker
}

// RateLimitTrackerUser returns the user key under which this client writes to
// the SharedRateLimitTracker. Empty when no tracker is attached. Exported for
// tests that verify the resolved identity is propagated correctly.
func (c *Client) RateLimitTrackerUser() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.trackerUser
}

// installHeaderInterceptor wraps the underlying http.Client's Transport with a
// RoundTripper that captures GitHub rate-limit response headers and feeds them
// into the tracker (when one is attached). Idempotent — re-wrapping is safe.
func (c *Client) installHeaderInterceptor() {
	if c.http == nil {
		return
	}
	base := c.http.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	// Avoid double-wrapping if installHeaderInterceptor is called twice.
	if _, already := base.(*rateLimitHeaderTransport); already {
		return
	}
	// Scope the ETag layer to this client's own API host (Issue #486
	// should-fix): captured once here from graphqlURL so it works for GHES
	// too. A parse failure leaves apiHost empty, which disables caching
	// entirely (fail closed) rather than caching every host the shared
	// http.Client happens to talk to — including signed, single-use
	// redirect targets like the Actions log blob-storage host.
	var apiHost string
	if u, err := url.Parse(c.graphqlURL); err == nil {
		apiHost = u.Host
	}
	c.http.Transport = &rateLimitHeaderTransport{
		base:    base,
		client:  c,
		etags:   newETagCache(etagCacheMaxEntries),
		apiHost: apiHost,
	}
}

// etagCacheMaxEntries bounds how many distinct GET URLs the client's ETag
// cache remembers (Issue #486). Recurring polls (attention sweep: repo
// metadata, required checks, check runs, open PR lists) touch a small,
// stable set of URLs per repo — a few hundred entries covers many repos with
// headroom, without letting a long-running process (VSCode extension host,
// daemon) grow this unbounded. Oldest entries are evicted first once the
// limit is reached.
const etagCacheMaxEntries = 256

// etagCacheMaxBodyBytes bounds the size of any single cached response body.
// The REST GETs the pipeline polls (repo metadata, check runs, PR lists) are
// small JSON payloads; a response larger than this is simply never cached —
// the endpoint always pays full request price on every call, which is the
// documented fallback for responses that don't fit the cache, not an error.
// The READ is bounded too, not just the cache decision: the transport only
// ever buffers etagCacheMaxBodyBytes+1 bytes to decide whether a body fits,
// then hands the caller a stream splicing that buffered prefix back in front
// of the still-open remainder (see prefixedBody) — an oversized response is
// never fully read into memory by this layer, so a caller bounding its own
// read (e.g. CIService.fetchLogContent's io.LimitReader over a multi-hundred
// MB CI log archive) still gets the memory behavior it asked for.
const etagCacheMaxBodyBytes = 1 << 20 // 1 MiB

// etagCacheMaxBytes bounds the cache's total retained body bytes across all
// entries, independent of the entry-count cap (Issue #486 should-fix).
// Without it, a long-running process (VSCode extension host, `nightgauge
// serve` daemon) could retain up to etagCacheMaxEntries * etagCacheMaxBodyBytes
// (256 MiB) even though the typical cached payload is far smaller. Eviction
// (see etagCache.set) removes least-recently-used entries until both this
// budget and the entry-count cap are satisfied.
const etagCacheMaxBytes = 32 << 20 // 32 MiB

// etagCacheEntry is one cached GET response (ETag + body + representation
// headers) keyed by request URL. header is a deep copy of the 200 response's
// header set, restored on a later 304 replay (Issue #486 must-fix): a 304 is
// only obliged to echo a handful of headers (RFC 9110 §15.4.5), so anything
// else — e.g. X-OAuth-Scopes — would otherwise silently vanish from a
// replayed response.
type etagCacheEntry struct {
	etag   string
	body   []byte
	header http.Header
}

// etagCache is a small, size- and byte-bounded cache mapping a request URL to
// the last ETag/body/header set observed for it (Issue #486), scoped to one
// rateLimitHeaderTransport (one Client). Eviction is LRU: both `get` and
// `set` (on a refresh of an existing key) promote the entry to the
// most-recently-used end of order, so a URL that is polled every sweep stays
// resident while one-shot URLs (a redirect target, a per-branch/per-SHA
// endpoint) age out first — instead of FIFO-by-first-insertion, which would
// let a single cold one-shot URL evict a hot, repeatedly-polled entry.
type etagCache struct {
	mu        sync.Mutex
	entries   map[string]*etagCacheEntry
	order     []string // least-recently-used first, most-recently-used last
	limit     int
	byteLimit int
	bytes     int // sum of len(entry.body) across all entries
}

func newETagCache(limit int) *etagCache {
	return &etagCache{entries: make(map[string]*etagCacheEntry), limit: limit, byteLimit: etagCacheMaxBytes}
}

func (c *etagCache) get(url string) (*etagCacheEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[url]
	if ok {
		c.promote(url)
	}
	return e, ok
}

// promote moves url to the most-recently-used (tail) end of order. Callers
// must hold c.mu. A linear scan is fine at this cache's bounded (hundreds of
// entries) size.
func (c *etagCache) promote(url string) {
	for i, k := range c.order {
		if k == url {
			c.order = append(c.order[:i], c.order[i+1:]...)
			c.order = append(c.order, url)
			return
		}
	}
}

func (c *etagCache) set(url, etag string, body []byte, header http.Header) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if existing, exists := c.entries[url]; exists {
		c.bytes -= len(existing.body)
		c.promote(url)
	} else {
		c.order = append(c.order, url)
	}
	c.entries[url] = &etagCacheEntry{etag: etag, body: body, header: header}
	c.bytes += len(body)

	// Evict least-recently-used entries until both the byte budget and the
	// entry-count cap are satisfied.
	for len(c.order) > 0 && ((c.byteLimit > 0 && c.bytes > c.byteLimit) || (c.limit > 0 && len(c.order) > c.limit)) {
		oldest := c.order[0]
		c.order = c.order[1:]
		if e, ok := c.entries[oldest]; ok {
			c.bytes -= len(e.body)
			delete(c.entries, oldest)
		}
	}
}

// rateLimitHeaderTransport intercepts HTTP responses to extract GitHub's
// X-RateLimit-* headers and feed them into the client's tracker. It does NOT
// short-circuit requests — gating happens in query/mutate before the call is
// dispatched, not at the transport layer (which would race with concurrent
// in-flight calls).
//
// It also implements conditional GET (Issue #486): repeat GETs to the same
// URL carry If-None-Match from etags, and a 304 response is served from the
// cached body instead of being surfaced as a (near-always empty) 304 to the
// caller. Endpoints that never return an ETag are simply never cached — the
// next GET to that URL pays full price again, silently, no error. The cache
// is scoped to apiHost (Issue #486 should-fix): a GET to any other host —
// e.g. the Actions blob-storage host GitHub 302-redirects log downloads to —
// skips the ETag layer entirely, so a signed, single-use redirect target
// never occupies a cache slot or gets an If-None-Match it can't honor.
type rateLimitHeaderTransport struct {
	base    http.RoundTripper
	client  *Client
	etags   *etagCache
	apiHost string
}

// prefixedBody splices an already-read prefix back in front of the
// still-open remainder of a response body, so a caller that bounds its own
// read (e.g. CIService.fetchLogContent's io.LimitReader) receives exactly
// the bytes it would have without the ETag layer in front of it. The
// transport never buffers more than etagCacheMaxBodyBytes+1 bytes to make
// the cache/no-cache decision — everything past that stays unread until (and
// unless) the caller asks for it.
type prefixedBody struct {
	r io.Reader
	c io.Closer
}

func (b *prefixedBody) Read(p []byte) (int, error) { return b.r.Read(p) }
func (b *prefixedBody) Close() error               { return b.c.Close() }

func (t *rateLimitHeaderTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	// Ledger bookkeeping is captured before the call and written after it, so
	// a request that fails or is served from the ETag cache is still counted.
	// The whole block collapses to one nil check when the ledger is off.
	ledger := activeAPILedger()
	var (
		ledgerStart time.Time
		ledgerRec   APILedgerRecord
	)
	if ledger != nil {
		ledgerStart = ledgerNow()
		ledgerRec = APILedgerRecord{
			Method: req.Method,
			Path:   req.URL.Path,
			Op:     ledgerGraphQLOp(req),
			Caller: ledgerCaller(),
			PID:    os.Getpid(),
		}
		if t.client != nil {
			ledgerRec.Identity = t.client.ledgerIdentity.Load()
		}
	}

	// Conditional GET: attach If-None-Match when we've cached a prior
	// response for this exact URL. GET-only — mutating verbs (POST/PATCH)
	// are never conditionally cached, and GitHub does not issue meaningful
	// ETags for them here. Host-scoped — see the apiHost doc on the struct.
	var cacheKey string
	var cached *etagCacheEntry
	// A request that carries its own If-None-Match (condGet, backed by the
	// persistent ConditionalStore) must see the server's real 304: this layer
	// rewriting it into a 200 would hide exactly the answer condGet reads.
	if t.etags != nil && req.Method == http.MethodGet && t.apiHost != "" && req.URL.Host == t.apiHost &&
		req.Context().Value(callerConditionalKey{}) == nil {
		// The Accept header is part of the key: the same URL answers a
		// different representation per media type (raw, diff, JSON), and a
		// 304 must hand back the one this caller asked for.
		cacheKey = req.Header.Get("Accept") + " " + req.URL.String()
		e, ok := t.etags.get(cacheKey)
		if !ok && t.client != nil {
			// A daemon restart empties the in-memory layer; the persistent
			// store still holds the last validator and body for this URL.
			if pe, pok := t.client.persistedResponse(cacheKey); pok {
				t.etags.set(cacheKey, pe.etag, pe.body, pe.header)
				e, ok = pe, true
			}
		}
		if ok {
			cached = e
			req = req.Clone(req.Context())
			req.Header.Set("If-None-Match", e.etag)
		}
	}

	resp, err := t.base.RoundTrip(req)
	if ledger != nil && resp != nil {
		// Captured before the 304-to-200 rewrite below, so the ledger records
		// what the server actually answered.
		ledgerRec.Status = resp.StatusCode
		// A 304 answered to condGet's own If-None-Match is as free as one
		// answered to this layer's, so the ledger marks both.
		if resp.StatusCode == http.StatusNotModified {
			ledgerRec.Cached = true
		}
	}
	if ledger != nil {
		defer func() {
			ledgerRec.TS = ledgerStart.UTC().Format(time.RFC3339Nano)
			ledgerRec.DurationMs = ledgerNow().Sub(ledgerStart).Milliseconds()
			remaining := ""
			if resp != nil {
				ledgerRec.Kind = resp.Header.Get("X-RateLimit-Resource")
				remaining = resp.Header.Get("X-RateLimit-Remaining")
				if v := resp.Header.Get("X-RateLimit-Reset"); v != "" {
					if n, cerr := strconv.ParseInt(v, 10, 64); cerr == nil {
						ledgerRec.Reset = n
					}
				}
				if v := resp.Header.Get("X-RateLimit-Limit"); v != "" {
					if n, cerr := strconv.Atoi(v); cerr == nil {
						ledgerRec.Limit = n
					}
				}
			}
			ledger.record(ledgerRec, remaining)
		}()
	}
	if err != nil || resp == nil {
		return resp, err
	}

	if cacheKey != "" {
		switch {
		case resp.StatusCode == http.StatusNotModified && cached != nil:
			// Flagged here rather than after the rewrite below: by the time
			// the deferred ledger write runs, this response says 200.
			ledgerRec.Cached = true
			// The server confirmed our cached copy is still current. Serve
			// the cached body in place of the (normally empty) 304 body.
			// Restore the cached 200's representation headers first, then
			// let every header THIS 304 actually carries win — Date, ETag,
			// and (critically) X-RateLimit-* must come from the 304, not the
			// stale cached 200, or the harvest below would feed a stale
			// `remaining` into the tracker and corrupt the gate. A 304 is
			// only obliged to echo a handful of headers (RFC 9110 §15.4.5),
			// so anything else the original 200 carried (e.g. X-OAuth-Scopes)
			// would otherwise silently vanish from the replayed response.
			// Framing headers are skipped: the replayed body is the decoded
			// cached body, not whatever the empty 304 body was framed as.
			for k, vv := range cached.header {
				if k == "Content-Length" || k == "Content-Encoding" || k == "Transfer-Encoding" {
					continue
				}
				if len(resp.Header.Values(k)) == 0 {
					resp.Header[k] = append([]string(nil), vv...)
				}
			}
			if resp.Body != nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
			}
			resp.StatusCode = http.StatusOK
			resp.Status = "200 OK"
			resp.ContentLength = int64(len(cached.body))
			resp.Body = io.NopCloser(bytes.NewReader(cached.body))
		case resp.StatusCode == http.StatusOK:
			if etag := resp.Header.Get("ETag"); etag != "" {
				orig := resp.Body
				head, readErr := io.ReadAll(io.LimitReader(orig, etagCacheMaxBodyBytes+1))
				if readErr != nil {
					orig.Close()
					return nil, readErr
				}
				if len(head) > etagCacheMaxBodyBytes {
					// Too large to cache: splice the buffered prefix back in
					// front of the still-open stream so the caller receives
					// every byte, and never buffer (or read) the remainder.
					// ContentLength is left exactly as the server reported
					// it. Nothing is cached — the stale entry (if any) for
					// this URL is left in place, since the server always
					// answers 200 here (ETags won't match a body we never
					// stored), so it's never wrongly served from cache.
					resp.Body = &prefixedBody{r: io.MultiReader(bytes.NewReader(head), orig), c: orig}
				} else {
					orig.Close()
					// Also replaces any existing (now-stale) cache entry for
					// this URL — changed upstream data always wins.
					t.etags.set(cacheKey, etag, head, resp.Header.Clone())
					if t.client != nil {
						t.client.persistResponse(cacheKey, etag, head, resp.Header)
					}
					resp.Body = io.NopCloser(bytes.NewReader(head))
					resp.ContentLength = int64(len(head))
				}
			}
			// No ETag on the response: this endpoint doesn't support
			// conditional requests. Nothing to cache — the next GET to the
			// same URL just pays full price again, silently.
		}
	}

	// Only act on GitHub API responses. Header names are case-insensitive
	// per RFC 7230; net/http canonicalizes on Get.
	remaining := resp.Header.Get("X-RateLimit-Remaining")
	if remaining == "" {
		return resp, err
	}
	limit := resp.Header.Get("X-RateLimit-Limit")
	reset := resp.Header.Get("X-RateLimit-Reset")

	c := t.client
	if c == nil {
		return resp, err
	}
	c.mu.Lock()
	tracker := c.tracker
	user := c.trackerUser
	c.mu.Unlock()
	if tracker == nil {
		return resp, err
	}
	// GitHub names the pool it charged, and that is the authority: it is the
	// same header the ledger records as Kind, and it is right for endpoints
	// that bill somewhere unexpected. When it is absent — a proxy that strips
	// it, a test server — fall back to the request path rather than to core,
	// because silently filing a GraphQL reading under core is precisely the
	// masking this split exists to end.
	resource := resp.Header.Get("X-RateLimit-Resource")
	if resource == "" {
		resource = c.resourceForRequest(resp.Request)
	}
	// Best-effort: a tracker write failure must never break a request.
	_, _ = tracker.SetFromHeaders(user, resource, remaining, limit, reset)
	return resp, err
}

// resourceForRequest infers the rate-limit pool from the request itself, for
// responses that carry no X-RateLimit-Resource header (a proxy that strips it,
// a test server). The client already knows the endpoint it sends GraphQL to,
// so compare against that rather than pattern-matching a path: httptest
// servers have no path at all, and getting this wrong files a GraphQL reading
// under core, which is the masking this split exists to end.
func (c *Client) resourceForRequest(req *http.Request) string {
	if req == nil || req.URL == nil {
		return ResourceCore
	}
	c.mu.Lock()
	gqlURL := c.graphqlURL
	c.mu.Unlock()
	if gqlURL != "" && strings.HasPrefix(req.URL.String(), gqlURL) {
		return ResourceGraphQL
	}
	if req.URL.Path == "/graphql" || strings.HasSuffix(req.URL.Path, "/graphql") {
		return ResourceGraphQL
	}
	return ResourceCore
}

// rateLimitResetWait reports whether the attached tracker shows a fresh
// below-floor reading inside an un-elapsed reset window, and if so how long
// until that window resets. Returns (0, false) when not gated: no tracker, a
// missing/stale/unreadable entry, enough quota, or a reset that already passed
// (the next API response will refresh us, so gating would be pointlessly
// pessimistic). The one-line "rate limit gated" decision is logged here so the
// fail-fast and wait paths share identical operator-visible output.
func (c *Client) rateLimitResetWait(resource string) (time.Duration, bool) {
	return c.headroomGate(resource).resetWait()
}

// headroomGate is the rate-limit gate as a value, decoupled from *Client.
//
// The gate is a statement about a MACHINE-WIDE budget — the shared tracker
// file exists precisely so every process on one token reads one view of it —
// so code that never builds a *Client must be able to pay it too. `gh`
// subprocesses are exactly that code (#1913): they spend from the same budget
// and, before this, walked past the gate entirely. Keeping one implementation
// here rather than two is the whole point: two gates drift, and the drift is
// invisible until a stage drains the window the next stage needed.
type headroomGate struct {
	tracker *SharedRateLimitTracker
	user    string
	// resource is the pool this gate protects (ResourceCore / ResourceGraphQL).
	// Empty means "the caller cannot know", and gates on the lower of the two.
	resource string
	// wait flips fail-fast (ErrRateLimitGated) to wait-for-reset.
	wait     bool
	logger   func(format string, args ...interface{})
	jitter   func() time.Duration
	governor *gateReleaseGovernor
}

// headroomGate builds the gate this client pays from its own wiring.
func (c *Client) headroomGate(resource string) headroomGate {
	c.mu.Lock()
	g := headroomGate{
		tracker:  c.tracker,
		user:     c.trackerUser,
		resource: resource,
		wait:     c.rateLimitWaitOnGate,
		logger:   c.gateLogger,
	}
	c.mu.Unlock()
	g.jitter = c.gateJitter
	g.governor = c.governor()
	return g
}

func (g headroomGate) log() func(format string, args ...interface{}) {
	if g.logger == nil {
		return log.Printf
	}
	return g.logger
}

// resetWait reports whether the tracker shows a fresh below-floor reading
// inside an un-elapsed reset window, and if so how long until it resets.
func (g headroomGate) resetWait() (time.Duration, bool) {
	tracker := g.tracker
	user := g.user
	logger := g.log()
	if tracker == nil {
		return 0, false
	}
	var entry *SharedTrackerEntry
	var fresh bool
	var err error
	if g.resource == "" {
		entry, fresh, err = tracker.GetBudgetAcrossPools(user)
	} else {
		entry, fresh, err = tracker.GetBudget(user, g.resource)
	}
	if err != nil || entry == nil {
		return 0, false
	}
	floor := rateLimitFloor()
	if entry.Remaining >= floor {
		return 0, false
	}
	now := time.Now().Unix()
	if entry.ResetAt > 0 && entry.ResetAt <= now {
		return 0, false
	}
	// A below-floor reading is NOT discarded for being stale. Freshness and
	// expiry answer different questions, and conflating them is what made this
	// gate dead code for most of its wall-clock life: producers, short-lived
	// CLI processes and the attention sweep each start with a tracker entry
	// older than SharedTrackerMinCheckIntervalSecs (15s), so `!fresh` opened
	// the gate on a budget already known to be exhausted, and they spent into
	// a zero balance. On 2026-09-21 the machine's tracker was 7h44m stale while
	// the account exhausted its GraphQL quota twice.
	//
	// ResetAt is the authority for an exhaustion reading: until that second
	// elapses the budget CANNOT have recovered, however old the reading is, and
	// the check above already releases the gate once it has. Staleness only
	// matters when there is no reset to reason about, so freshness is required
	// only for an entry that carries no ResetAt.
	if entry.ResetAt <= 0 && !fresh {
		return 0, false
	}
	resetIn := time.Duration(entry.ResetAt-now) * time.Second
	logger("github: rate limit gated (pool=%s remaining=%d floor=%d reset_in=%s user=%q)",
		g.poolLabel(), entry.Remaining, floor, resetIn, user)
	return resetIn, true
}

// await is the pre-call gate: fail fast, or wait out the reset window bounded
// by maxFullExhaustionWait and ctx.
func (g headroomGate) await(ctx context.Context) error {
	resetIn, gated := g.resetWait()
	if !gated {
		return nil
	}
	if !g.wait {
		return fmt.Errorf("%w: floor=%d reset_in=%s", ErrRateLimitGated, rateLimitFloor(), resetIn)
	}
	sleep := resetIn + 500*time.Millisecond
	if sleep > maxFullExhaustionWait {
		sleep = maxFullExhaustionWait
	}
	// Jitter after the cap: the cap bounds how long the reset may keep us; the
	// jitter is the deliberate spread between processes and must survive it.
	jitter := time.Duration(0)
	if g.jitter != nil {
		jitter = g.jitter()
	}
	sleep += jitter
	logger := g.log()
	logger("github: rate limit gated — waiting %s for reset before retrying (jitter=%s user=%q)",
		sleep.Round(time.Second), jitter.Round(time.Millisecond), g.user)
	gov := g.governor
	if gov == nil {
		gov = processGateGovernor
	}
	gov.enqueue()
	defer gov.dequeue()
	select {
	case <-time.After(sleep):
	case <-ctx.Done():
		return ctx.Err()
	}
	// The window is open. Leave one at a time so a burst of sleepers does not
	// re-fire into the fresh window as a single wave.
	return gov.release(ctx, logger)
}

// waitRateLimitGate is the pre-call rate-limit gate used by query/mutate/REST.
//
// Default (fail-fast): when the tracker shows a fresh below-floor reading it
// returns ErrRateLimitGated immediately — the right behavior for dispatch /
// preflight callers that should skip and try other work.
//
// With WithRateLimitWait enabled: instead of failing it WAITS for the reset
// window — bounded by maxFullExhaustionWait AND the caller's context — then
// returns nil so the call proceeds (the response path absorbs any residual
// 429). A context that expires mid-wait returns ctx.Err(), so a short-ctx call
// bails fast while a long-ctx recovery op waits the reset out. Issue #3976.
func (c *Client) waitRateLimitGate(ctx context.Context, resource string) error {
	return c.headroomGate(resource).await(ctx)
}

// poolLabel names the gate's pool for operator output.
func (g headroomGate) poolLabel() string {
	if g.resource == "" {
		return "core+graphql"
	}
	return g.resource
}

// ResolveTokenForUser returns the GitHub token for the given gh CLI user.
// Calls: gh auth token --user <user>
// Returns error if gh is not installed or user is not authenticated.
// A deprecation warning is emitted to stderr unless suppressWarning is true.
func ResolveTokenForUser(user string, suppressWarning bool) (string, error) {
	if !suppressWarning {
		fmt.Fprint(os.Stderr, ghFallbackWarning())
	}
	return execGHAuthTokenForUser(user)
}

// NewClientForUser creates a GitHub GraphQL client for the given gh CLI user.
// Falls back to NewClient() (GITHUB_TOKEN env var) if user is empty.
// A deprecation warning is emitted to stderr unless suppressWarning is true.
func NewClientForUser(user string, suppressWarning bool) (*Client, error) {
	if user == "" {
		return NewClient()
	}
	token, err := ResolveTokenForUser(user, suppressWarning)
	if err != nil {
		return nil, err
	}
	return NewClientWithToken(token), nil
}

// ValidateTokenScopes checks the GitHub token for the minimum required scopes
// (repo, project, read:org). It is non-blocking: failures are logged as warnings
// and nil is always returned so the caller is never blocked.
//
// The token value is never logged; only "provided token" appears in messages.
func ValidateTokenScopes(ctx context.Context, token string) {
	if token == "" {
		return
	}

	req, err := http.NewRequestWithContext(ctx, "GET", "https://api.github.com/user", nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: token scope validation: could not build request: %v\n", err)
		return
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: token scope validation: request failed: %v\n", err)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized {
		fmt.Fprintln(os.Stderr, "warning: GitHub token appears to be invalid (401 Unauthorized)")
		return
	}

	scopeHeader := resp.Header.Get("X-OAuth-Scopes")
	if scopeHeader == "" {
		// Fine-grained PATs don't return this header; skip validation silently.
		return
	}

	actualScopes := make([]string, 0, 4)
	for _, scope := range strings.Split(scopeHeader, ",") {
		if s := strings.TrimSpace(scope); s != "" {
			actualScopes = append(actualScopes, s)
		}
	}

	requiredScopes := []string{"repo", "project"}
	missing := make([]string, 0, len(requiredScopes)+1)
	for _, required := range requiredScopes {
		found := false
		for _, scope := range actualScopes {
			if scope == required {
				found = true
				break
			}
		}
		if !found {
			missing = append(missing, required)
		}
	}
	if !HasOrgReadAccess(actualScopes) {
		missing = append(missing, "read:org")
	}
	if len(missing) > 0 {
		fmt.Fprintf(os.Stderr, "warning: GitHub token may be missing required scopes: %s (have: %s)\n",
			strings.Join(missing, ", "), scopeHeader)
	}
}

// maxRetries is the maximum number of retry attempts for rate-limited requests.
const maxRetries = 3

// maxRateLimitWait caps the wait for transient / secondary rate limit errors
// where the limit still has quota remaining but a burst was rejected.
const maxRateLimitWait = 30 * time.Second

// maxFullExhaustionWait caps the wait when the primary rate limit is fully
// exhausted (remaining = 0). GitHub's hourly limit resets within 60 minutes;
// 75 minutes absorbs any clock skew or delayed reset.
const maxFullExhaustionWait = 75 * time.Minute

// Query executes a GraphQL query with rate limiting and retry on rate limit errors.
func (c *Client) Query(ctx context.Context, q interface{}, variables map[string]interface{}) error {
	return c.query(ctx, q, variables)
}

// Mutate executes a GraphQL mutation with rate limiting and retry.
func (c *Client) Mutate(ctx context.Context, m interface{}, input map[string]interface{}) error {
	return c.mutate(ctx, m, input)
}

// query executes a GraphQL query with rate limiting and retry on rate limit errors.
func (c *Client) query(ctx context.Context, q interface{}, variables map[string]interface{}) error {
	if err := c.waitRateLimitGate(ctx, ResourceGraphQL); err != nil {
		return err
	}
	for attempt := 0; attempt <= maxRetries; attempt++ {
		if err := c.limiter.Wait(ctx); err != nil {
			return fmt.Errorf("rate limiter: %w", err)
		}

		err := c.gql.Query(ctx, q, variables)
		if err == nil {
			return nil
		}

		if !isRateLimited(err) || attempt == maxRetries {
			return err
		}

		backoff := c.computeRateLimitBackoff(ctx, err, attempt)
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// mutate executes a GraphQL mutation with rate limiting and retry.
func (c *Client) mutate(ctx context.Context, m interface{}, input map[string]interface{}) error {
	if err := c.waitRateLimitGate(ctx, ResourceGraphQL); err != nil {
		return err
	}
	for attempt := 0; attempt <= maxRetries; attempt++ {
		if err := c.limiter.Wait(ctx); err != nil {
			return fmt.Errorf("rate limiter: %w", err)
		}

		err := c.gql.Mutate(ctx, m, input)
		if err == nil {
			return nil
		}

		// Mutations retry on two transient shapes: rate limiting (as query
		// does) and the Projects V2 write conflict, which only mutations see.
		if attempt == maxRetries || !(isRateLimited(err) || isTemporaryConflict(err)) {
			return err
		}

		var backoff time.Duration
		if isTemporaryConflict(err) {
			// Not a quota problem: no rateLimit query, just a short pause.
			backoff = retryAfter(err, attempt)
		} else {
			backoff = c.computeRateLimitBackoff(ctx, err, attempt)
		}
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// queryRaw executes a raw GraphQL query string (for aliases and other features
// not supported by the shurcooL struct-based API). Returns the raw JSON body.
//
// It is paced and retried the way Client.query is. It waits on the rate-limit
// floor gate before the first request, so below the floor a fail-fast client
// sends nothing and returns ErrRateLimitGated. It retries a rate-limited
// answer after computeRateLimitBackoff: a 429, a 403 that carries a rate-limit
// signal, or a 200 whose GraphQL errors are rate-limited (GitHub's
// RATE_LIMITED, which the struct client sees as an error and retries). A 403
// without that signal is a permission failure and is returned at once. When
// the retries run out, the error wraps forge.ErrRateLimited, so a caller can
// tell an exhausted budget from a genuine 403 with errors.Is.
//
// Any other GraphQL error in a 200 body is left in the body for the caller to
// judge: partial data alongside errors is a normal answer.
func (c *Client) queryRaw(ctx context.Context, query string, variables map[string]interface{}) ([]byte, error) {
	if err := c.waitRateLimitGate(ctx, ResourceGraphQL); err != nil {
		return nil, err
	}
	body, err := json.Marshal(map[string]interface{}{
		"query":     query,
		"variables": variables,
	})
	if err != nil {
		return nil, fmt.Errorf("marshal query: %w", err)
	}
	for attempt := 0; ; attempt++ {
		if err := c.limiter.Wait(ctx); err != nil {
			return nil, fmt.Errorf("rate limiter: %w", err)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.graphqlURL, bytes.NewReader(body))
		if err != nil {
			return nil, fmt.Errorf("create request: %w", err)
		}
		req.Header.Set("Content-Type", "application/json")

		// limited says why this attempt was rate limited; nil means it was not.
		var limited error
		resp, err := c.http.Do(req)
		if err != nil {
			if !isRateLimited(err) {
				return nil, err
			}
			limited = err
		} else {
			respBody, readErr := io.ReadAll(resp.Body)
			resp.Body.Close()
			if readErr != nil {
				return nil, fmt.Errorf("read response: %w", readErr)
			}
			limited = rawRateLimitSignal(resp, respBody)
			if limited == nil {
				if resp.StatusCode != http.StatusOK {
					return nil, fmt.Errorf("graphql request failed with status %d: %s", resp.StatusCode, string(respBody))
				}
				return respBody, nil
			}
		}
		if attempt == maxRetries {
			return nil, fmt.Errorf("graphql request: %w after %d attempts: %w", forge.ErrRateLimited, attempt+1, limited)
		}
		select {
		case <-time.After(c.computeRateLimitBackoff(ctx, limited, attempt)):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// rawRateLimitSignal reports why a raw GraphQL response is a rate-limit answer,
// or nil when it is not one. A 429 always is. A 403 is when its body names a
// rate limit or its headers carry Retry-After or an empty primary budget;
// otherwise it is a permission failure. A 200 is when one of its GraphQL errors
// is RATE_LIMITED or names a rate limit. A Retry-After header is folded into
// the error in the "retry after N seconds" form computeRateLimitBackoff honours.
func rawRateLimitSignal(resp *http.Response, body []byte) error {
	hint := ""
	if ra := resp.Header.Get("Retry-After"); ra != "" {
		hint = "retry after " + ra + " seconds: "
	}
	switch resp.StatusCode {
	case http.StatusTooManyRequests:
		return fmt.Errorf("status %d: %s%s", resp.StatusCode, hint, body)
	case http.StatusForbidden:
		if restBodyLooksRateLimited(body) || hint != "" || resp.Header.Get("X-RateLimit-Remaining") == "0" {
			return fmt.Errorf("status %d: %s%s", resp.StatusCode, hint, body)
		}
	case http.StatusOK:
		var env struct {
			Errors []struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"errors"`
		}
		if json.Unmarshal(body, &env) != nil {
			return nil
		}
		for _, e := range env.Errors {
			if e.Type == "RATE_LIMITED" || isRateLimited(errors.New(e.Message)) {
				return fmt.Errorf("graphql error %s: %s%s", e.Type, hint, e.Message)
			}
		}
	}
	return nil
}

// restPost makes an authenticated REST POST request to the GitHub API.
// path must begin with "/" (e.g., "/orgs/nightgauge/projectsV2/1/views").
func (c *Client) restPost(ctx context.Context, path string, body interface{}) ([]byte, error) {
	return c.restDo(ctx, http.MethodPost, path, body)
}

// restGet makes an authenticated REST GET request to the GitHub API.
// path must begin with "/" (e.g., "/repos/owner/repo").
func (c *Client) restGet(ctx context.Context, path string) ([]byte, error) {
	return c.restDo(ctx, http.MethodGet, path, nil)
}

// restPatch makes an authenticated REST PATCH request to the GitHub API.
// path must begin with "/" (e.g., "/repos/owner/repo").
func (c *Client) restPatch(ctx context.Context, path string, body interface{}) ([]byte, error) {
	return c.restDo(ctx, http.MethodPatch, path, body)
}

// restDo performs an authenticated REST request and returns the raw body on
// 2xx, or an error on any non-2xx / transport failure. External contract is
// unchanged — a non-2xx is a fmt.Errorf error, exactly as every existing caller
// expects. Callers that need to distinguish a specific HTTP status (e.g. a 404
// meaning "absent") should use restDoStatus directly.
func (c *Client) restDo(ctx context.Context, method, path string, body interface{}) ([]byte, error) {
	respBody, status, err := c.restDoStatus(ctx, method, path, body)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("REST %s %s: status %d: %s", method, path, status, string(respBody))
	}
	return respBody, nil
}

// restDoStatus is the core authenticated REST request with the SAME rate-limit
// handling as the GraphQL path (Issue #3976): a pre-call gate (wait-for-reset
// when the client has WithRateLimitWait, else fail-fast) plus a retry loop that
// waits out a 403/429 rate-limit response. It returns the response body AND the
// HTTP status code; a non-2xx response is NOT an error here (the status is
// returned for the caller to classify — e.g. a 404 on the collaborator endpoint
// means "not a collaborator", a confirmed denial rather than an infra failure).
// A non-nil error is returned only for transport-level failures (request build,
// network, body read, context cancellation, exhausted retries).
//
// Before REST rate-limit handling existed, a quota dip failed repo-settings / PR
// / board REST calls instantly, contributing to the recurring "GraphQL/REST
// problems" cascade. The X-GitHub-Api-Version header is always set; Content-Type
// only when there is a body.
func (c *Client) restDoStatus(ctx context.Context, method, path string, body interface{}) ([]byte, int, error) {
	respBody, status, _, err := c.restDoURL(ctx, method, c.restBaseURL()+path, path, body, nil)
	return respBody, status, err
}

// restBaseURL is the REST API root derived from graphqlURL (the /graphql
// suffix stripped), so GHES and test servers are addressed the same way.
func (c *Client) restBaseURL() string {
	return strings.TrimSuffix(c.graphqlURL, "/graphql")
}

// restDoURL is restDoStatus over an absolute URL with extra request headers,
// also returning the response headers. label names the request in errors.
func (c *Client) restDoURL(ctx context.Context, method, url, label string, body interface{}, extra http.Header) ([]byte, int, http.Header, error) {
	path := label

	var data []byte
	if body != nil {
		var err error
		data, err = json.Marshal(body)
		if err != nil {
			return nil, 0, nil, fmt.Errorf("marshal REST %s body: %w", method, err)
		}
	}

	if err := c.waitRateLimitGate(ctx, ResourceCore); err != nil {
		return nil, 0, nil, err
	}

	retriedGateway := false
	for attempt := 0; attempt <= maxRetries; attempt++ {
		var reqBody io.Reader
		if data != nil {
			reqBody = bytes.NewReader(data)
		}
		req, err := http.NewRequestWithContext(ctx, method, url, reqBody)
		if err != nil {
			return nil, 0, nil, fmt.Errorf("create REST %s request: %w", method, err)
		}
		if data != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", "2026-03-10")
		for k, vv := range extra {
			for _, v := range vv {
				req.Header.Add(k, v)
			}
		}

		// Process-wide: every REST request in this process shares one bound on
		// requests in flight and one pause, so a burst of goroutines cannot
		// walk into GitHub's secondary limits together, and one Retry-After
		// holds all of them rather than only the goroutine that received it.
		if err := processRESTGate.acquire(ctx); err != nil {
			return nil, 0, nil, err
		}
		resp, err := c.http.Do(req)
		if err != nil {
			processRESTGate.release()
			return nil, 0, nil, fmt.Errorf("REST %s %s: %w", method, path, err)
		}
		respBody, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()
		processRESTGate.release()
		if readErr != nil {
			return nil, 0, nil, fmt.Errorf("read REST %s response body: %w", method, readErr)
		}

		// A gateway error (502/503/504) is GitHub's front end, not the
		// request: one retry after a short jittered pause, then it is the
		// caller's answer. Reads only: a write may already have been applied
		// behind a gateway that dropped the response, so repeating it is not
		// safe.
		if isGatewayStatus(resp.StatusCode) && !retriedGateway &&
			(method == http.MethodGet || method == http.MethodHead) {
			retriedGateway = true
			attempt--
			select {
			case <-time.After(gatewayRetryDelay()):
				continue
			case <-ctx.Done():
				return nil, 0, nil, ctx.Err()
			}
		}

		// 403/429 with a rate-limit signal → wait out the reset and retry
		// rather than surfacing a hard failure. computeRateLimitBackoff uses
		// the just-recorded X-RateLimit-* headers (fed to the tracker by the
		// response interceptor) / a GraphQL probe to size the wait.
		if (resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests) &&
			restBodyLooksRateLimited(respBody) && attempt < maxRetries {
			// Honor GitHub's Retry-After header when present (folded into the
			// error so computeRateLimitBackoff's "retry after N" parser uses
			// it); otherwise it probes / falls back to the tracker reset.
			rlErr := fmt.Errorf("status %d: %s", resp.StatusCode, string(respBody))
			if ra := resp.Header.Get("Retry-After"); ra != "" {
				rlErr = fmt.Errorf("status %d: retry after %s seconds: %s", resp.StatusCode, ra, string(respBody))
			}
			backoff := c.computeRateLimitBackoff(ctx, rlErr, attempt)
			// The pause is shared: the next acquire — this goroutine's retry
			// and every other REST caller's next request — waits it out.
			processRESTGate.pause(backoff)
			continue
		}

		return respBody, resp.StatusCode, resp.Header, nil
	}
	return nil, 0, nil, fmt.Errorf("REST %s %s: exhausted retries", method, path)
}

// restBodyLooksRateLimited reports whether a GitHub REST error body carries a
// rate-limit signal ("API rate limit exceeded", secondary rate limit, abuse
// detection) — distinguishing a throttled 403 from a genuine permission 403.
func restBodyLooksRateLimited(body []byte) bool {
	s := strings.ToLower(string(body))
	return strings.Contains(s, "rate limit") ||
		strings.Contains(s, "secondary rate") ||
		strings.Contains(s, "abuse detection")
}

// GetRepositoryID fetches the node ID for a repository (needed for mutations).
//
// REST since #849: `GET /repos/{o}/{r}` reports `node_id` directly, so this
// read bills the near-idle `core` bucket and is conditional-GET-able, while
// every mutation consuming the ID stays on GraphQL unchanged. Unlike
// RepoMetadata — which stays on GraphQL because REST names a `default_branch`
// for a repository that has none — the node ID is a fact both APIs carry
// identically. See docs/GITHUB_GRAPHQL_SCHEMA.md § Transport Classification.
//
// An empty node ID is an error, not a value: it would otherwise flow into
// createIssue / createPullRequest / createLabel as a blank repository ID and
// fail there, far from the read that produced it.
func (c *Client) GetRepositoryID(ctx context.Context, owner, name string) (string, error) {
	if owner == "" || name == "" {
		return "", fmt.Errorf("get repository ID: owner and repo are required")
	}
	path := fmt.Sprintf("/repos/%s/%s", url.PathEscape(owner), url.PathEscape(name))
	body, status, err := c.restDoStatus(ctx, http.MethodGet, path, nil)
	if err != nil {
		return "", fmt.Errorf("get repository ID for %s/%s: %w", owner, name, err)
	}
	if status < 200 || status >= 300 {
		return "", fmt.Errorf("get repository ID for %s/%s: %w",
			owner, name, restStatusErr(status, body))
	}
	var resp struct {
		NodeID string `json:"node_id"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return "", fmt.Errorf("get repository ID for %s/%s: decode: %w", owner, name, err)
	}
	if resp.NodeID == "" {
		return "", fmt.Errorf("get repository ID for %s/%s: response carried no node_id", owner, name)
	}
	return resp.NodeID, nil
}

// RateLimitInfo holds the current GitHub API rate limit state.
type RateLimitInfo struct {
	Remaining int   `json:"remaining"`
	Limit     int   `json:"limit"`
	ResetAt   int64 `json:"resetAt"` // Unix timestamp
}

// GetRateLimit checks the current GitHub GraphQL API rate limit without
// consuming a rate-limited request (uses the rateLimit query).
//
// GraphQL retained on purpose: GitHub does not charge the rateLimit query
// (docs/GITHUB_GRAPHQL_SCHEMA.md § GetRateLimit is free), so moving it gains
// nothing, and the GraphQL pool is best read from a GraphQL response.
func (c *Client) GetRateLimit(ctx context.Context) (*RateLimitInfo, error) {
	var q struct {
		RateLimit struct {
			Remaining graphql.Int
			Limit     graphql.Int
			ResetAt   graphql.String
		}
	}
	if err := c.query(ctx, &q, nil); err != nil {
		return nil, fmt.Errorf("get rate limit: %w", err)
	}

	resetTime, _ := time.Parse(time.RFC3339, string(q.RateLimit.ResetAt))
	return &RateLimitInfo{
		Remaining: int(q.RateLimit.Remaining),
		Limit:     int(q.RateLimit.Limit),
		ResetAt:   resetTime.Unix(),
	}, nil
}

// isTemporaryConflict reports GitHub's transient Projects V2 write conflict:
// "Your attempt to move this item created a temporary conflict. Please try
// again." GitHub returns it from addProjectV2ItemById /
// updateProjectV2ItemFieldValue when a board was created or mutated moments
// earlier and its item index has not settled; the same mutation succeeds on
// retry. Observed on the clean-install gate (workflow run 33688164814):
// `project add` on a board created ~20 s before, first attempt, fresh org.
// The message is the only signal GitHub gives -- there is no error code.
func isTemporaryConflict(err error) bool {
	if err == nil {
		return false
	}
	return contains(err.Error(), "created a temporary conflict")
}

// isRateLimited checks if an error is a GitHub rate limit error.
func isRateLimited(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return contains(msg, "rate limit") || contains(msg, "abuse detection") || contains(msg, "secondary rate")
}

// contains is a simple substring check to avoid importing strings.
func contains(s, substr string) bool {
	return len(s) >= len(substr) && searchString(s, substr)
}

func searchString(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}

// retryAfter calculates backoff duration. It checks for Retry-After header
// pattern in error messages, falling back to exponential backoff.
//
// This function is package-local and free of Client state for test
// simplicity; production retry paths use Client.computeRateLimitBackoff which
// additionally consults GitHub's rateLimit query for an accurate reset time.
func retryAfter(err error, attempt int) time.Duration {
	if d, ok := parseRetryAfter(err); ok {
		return d
	}
	// Exponential backoff: 1s, 2s, 4s
	return time.Duration(1<<uint(attempt)) * time.Second
}

// parseRetryAfter extracts a wait duration from a "retry after N seconds"
// hint in an error message, if present.
func parseRetryAfter(err error) (time.Duration, bool) {
	if err == nil {
		return 0, false
	}
	msg := err.Error()
	for i := 0; i < len(msg)-6; i++ {
		if msg[i:i+6] == "after " {
			end := i + 6
			for end < len(msg) && msg[end] >= '0' && msg[end] <= '9' {
				end++
			}
			if end > i+6 {
				if secs, err := strconv.Atoi(msg[i+6 : end]); err == nil {
					return time.Duration(secs) * time.Second, true
				}
			}
		}
	}
	return 0, false
}

// computeRateLimitBackoff returns how long the retry loop should wait before
// its next attempt. Preference order:
//  1. Explicit "retry after N seconds" hint in the error (honored as-is,
//     capped at maxRateLimitWait).
//  2. Actual resetAt from GitHub's free rateLimit GraphQL query. When
//     remaining == 0 (fully exhausted), the full reset time is used so the
//     pipeline recovers rather than failing after 90s of futile retries.
//     When remaining > 0 (transient burst limit), capped at maxRateLimitWait.
//  3. Cached reset time from the SharedRateLimitTracker (probe also rate-limited).
//  4. Exponential fallback (1s / 2s / 4s).
//
// The rateLimit probe uses the underlying gql client directly so it does not
// recurse through the retry loop, and it uses a short context timeout so a
// slow probe doesn't multiply waiting time.
func (c *Client) computeRateLimitBackoff(ctx context.Context, err error, attempt int) time.Duration {
	if d, ok := parseRetryAfter(err); ok {
		return capRateLimitWait(d)
	}

	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var q struct {
		RateLimit struct {
			Remaining graphql.Int
			ResetAt   graphql.String
		}
	}
	if probeErr := c.gql.Query(probeCtx, &q, nil); probeErr == nil {
		if int(q.RateLimit.Remaining) > 0 {
			// The limit already cleared between the failing call and our probe;
			// a tiny pause is enough for the local limiter to catch up.
			return 500 * time.Millisecond
		}
		if reset, parseErr := time.Parse(time.RFC3339, string(q.RateLimit.ResetAt)); parseErr == nil {
			until := time.Until(reset) + 500*time.Millisecond
			if until > 0 {
				// Fully exhausted (remaining=0): wait until the actual reset so
				// the pipeline recovers automatically instead of failing after
				// 3 × 30s of futile retries.
				log.Printf("github: rate limit fully exhausted (user=%q), waiting %s until reset",
					c.trackerUser, until.Round(time.Second))
				return capFullExhaustionWait(until)
			}
		}
	} else if c.tracker != nil {
		// Probe also failed (rate limited). Fall back to the tracker's cached
		// ResetAt so we still wait for the actual reset rather than using the
		// short exponential fallback.
		if entry, _, trackerErr := c.tracker.Get(c.trackerUser, ResourceGraphQL); trackerErr == nil && entry != nil && entry.ResetAt > 0 {
			until := time.Duration(entry.ResetAt-time.Now().Unix())*time.Second + 500*time.Millisecond
			if until > 0 {
				log.Printf("github: rate limit fully exhausted, probe failed — using cached reset (user=%q), waiting %s",
					c.trackerUser, until.Round(time.Second))
				return capFullExhaustionWait(until)
			}
		}
	}

	// Exponential fallback: 1s, 2s, 4s.
	return time.Duration(1<<uint(attempt)) * time.Second
}

// capRateLimitWait bounds a wait duration to maxRateLimitWait for transient
// burst / secondary rate limit errors where quota is not fully exhausted.
func capRateLimitWait(d time.Duration) time.Duration {
	if d <= 0 {
		return 500 * time.Millisecond
	}
	if d > maxRateLimitWait {
		return maxRateLimitWait
	}
	return d
}

// capFullExhaustionWait bounds a wait to maxFullExhaustionWait for full quota
// exhaustion (remaining = 0). Unlike capRateLimitWait, this allows waiting the
// full hourly reset window so the pipeline can recover automatically.
func capFullExhaustionWait(d time.Duration) time.Duration {
	if d <= 0 {
		return 500 * time.Millisecond
	}
	if d > maxFullExhaustionWait {
		return maxFullExhaustionWait
	}
	return d
}
