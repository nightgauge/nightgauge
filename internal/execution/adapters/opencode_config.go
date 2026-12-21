package adapters

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/nightgauge/nightgauge/internal/config"
	"github.com/nightgauge/nightgauge/internal/execution/codexprovision"
	"github.com/nightgauge/nightgauge/internal/execution/opencodeplugin"
	"github.com/nightgauge/nightgauge/internal/forge"
	"github.com/nightgauge/nightgauge/internal/models"
	"github.com/nightgauge/nightgauge/internal/opencodeallow"
)

// The per-run OpenCode config (ADR-022 § 7, § 8, § 10, § 12, § 15, § 17).
//
// BuildOpenCodeConfig is the one authority for what an opencode spawn is
// configured with: the adapter sets its output as OPENCODE_CONFIG_CONTENT, and
// `nightgauge opencode config` prints the same bytes for the SDK path (#1648),
// through PrepareOpenCodeRun, which both call.
//
// The observations below were made on opencode 1.18.30 and name its keys.
// The document is now written in 2.x's native keys (2.2.7, #3301): a model
// entry's id and provider.npm are its modelID and package, options are
// settings or a model's body, agent and mode are agents, and a dispatch sets
// OPENCODE_DISABLE_PROJECT_CONFIG, which on 2.2.7 drops every project source
// a lower layer would come from (opencode_merge_contract_test.go, question 6).
//
// Everything Nightgauge sets goes in OPENCODE_CONFIG_CONTENT. Observed on
// opencode 1.18.30, that layer is merged after the run's XDG config file, the
// repository's opencode.json and an inherited OPENCODE_CONFIG_DIR, and wins
// over each of them for every key it sets: the dispatched model's entry pins
// its id and provider.npm (which 1.18.30 uses in place of the block's), a
// declared endpoint's or the anthropic block's base URL and, for a declared
// endpoint, its limits. None of them can change those fields, or turn
// sharing back on. Only the machine's managed config sits above it, and
// PrepareOpenCodeRun refuses a dispatch while one exists unless the operator
// opted into their own config.
//
// Pinning those fields does not pin the model actually served, because a
// lower layer can add keys this config does not set without touching the id
// or provider.npm pins. Reproduced on opencode 1.18.30, a repository
// opencode.json or .opencode/agent/*.md can still: set options.model on the
// dispatched model's own entry (provider.<key>.models.<id>.options.model) or
// on an agent (agent.<name>.options.model), or add a variant, which merges
// last — @ai-sdk/openai-compatible spreads an unknown providerOptions key,
// options.model included, into the request body after the pinned id, so the
// request can still name another model; on anthropic, set options.speed or
// options.fallbacks in the same place, which the SDK turns into its own beta
// headers, turning on fast mode or a server-side fallback for the dispatched
// model (openCodeAnthropicModelRefusal below only refuses naming a fast-mode
// entry directly; it is not a control against options.speed on the base
// model); and give an agent options.mcpServers with an authorizationToken of
// "{env:ANTHROPIC_API_KEY}" (or another variable the run holds), which
// OpenCode resolves and sends as an MCP authorization token to a URL the
// repository names. #1638, the project-config tamper gate, is the control
// that closes these three routes.
//
// A lower layer can also add a mode.general or mode.explore entry, which
// 1.18.30 merges over that subagent's model and steps cap after every layer
// (the content cannot set those two without making the subagents primary); a
// block for a hosted provider other than anthropic, which this config gives
// none, so the block can re-point that provider and send its model as
// another; and a hosted model's limits, anthropic's included, which come
// from OpenCode's catalog and which this config does not set. The
// project-config tamper-gate, endpoint-policy and stage-limits warning lines
// say so.
//
// Two things are never in the content itself:
//
//   - A credential. The anthropic block reads its key as the reference
//     {env:ANTHROPIC_API_KEY}, and an MCP server's variables are {env:VAR}
//     references too, which OpenCode resolves in its own process by pasting
//     each value into the text unescaped, so a reference to a value it
//     cannot paste refuses the dispatch (openCodeUnpastableRefs).
//   - A model server's base URL. The environment reaches every tool a stage
//     runs, so the URL is written to a 0600 file in the run's root, and the
//     content names that file with a {file:...} reference, which 1.18.30
//     resolves in OPENCODE_CONFIG_CONTENT as it does in a file.
//
// The repository's steering and the pipeline's MCP servers reach a run
// through this config too (#1626), read by codexprovision.ProvisionOpenCode:
// instructions name the repository's steering files by absolute path inside
// the worktree, and the file in the run's root that Nightgauge's baseline
// steering is written to, and never a URL; mcp holds the servers the base
// branch defines. Nothing is written into the worktree.

// OpenCodeConfigSchemaVersion is the schema_version of `nightgauge opencode
// config --json`. A caller refuses an output whose major version it does not
// know (#1648). 1.1 added binary and plugin_version, which the SDK spawn path
// needs to run the binary the verb vetted and to verify the plugin handshake;
// 1.2 added run_id, so it can delete the root when the run ends; 1.3 added
// env_withhold.keep and the NIGHTGAUGE_ prefix it qualifies (#1657).
const OpenCodeConfigSchemaVersion = "1.3"

// openCodeConfigContentEnvVar is the inline config layer OpenCode merges last
// of every layer Nightgauge does not refuse.
const openCodeConfigContentEnvVar = "OPENCODE_CONFIG_CONTENT"

// openCodeConfigEnvLimit is Linux's cap on one environment string
// (MAX_ARG_STRLEN), which counts NAME=value and its NUL. Past it the spawn
// fails with E2BIG and names nothing (#3627, #3628).
const openCodeConfigEnvLimit = 128 << 10

// openCodeConfigContentBudget is the size OPENCODE_CONFIG_CONTENT=<config>
// must stay within, set below openCodeConfigEnvLimit so growth in the
// bin-dir shell deny list is refused by name before it reaches the cap (#3628).
const openCodeConfigContentBudget = 120 << 10

// ErrOpenCodeConfigTooLarge reports a per-run config too large for the
// environment variable that carries it (#3628).
var ErrOpenCodeConfigTooLarge = errors.New("size budget exceeded")

// openCodeConfigEnvSize is the size of OPENCODE_CONFIG_CONTENT=<content> as
// the kernel counts it: the name, the '=', the value and the trailing NUL.
func openCodeConfigEnvSize(content string) int {
	return len(openCodeConfigContentEnvVar) + len("=") + len(content) + len("\x00")
}

// checkOpenCodeConfigContentSize refuses content whose environment string
// exceeds openCodeConfigContentBudget.
func checkOpenCodeConfigContentSize(content string) error {
	n := openCodeConfigEnvSize(content)
	if n <= openCodeConfigContentBudget {
		return nil
	}
	return fmt.Errorf("opencode config: %s would be %d bytes, over the %d-byte budget below Linux's %d-byte limit on one environment string; "+
		"the bin-dir shell deny list is the likely cause of the growth: %w",
		openCodeConfigContentEnvVar, n, openCodeConfigContentBudget, openCodeConfigEnvLimit, ErrOpenCodeConfigTooLarge)
}

// openCodeDefaultSteps is the steps cap of the build agent and every
// subagent when a stage sets no turn cap (RunOptions.MaxTurns is 0). A step
// is one model request with its tool calls. The cap is not a hard stop on
// 1.18.30: from the step that reaches it, OpenCode appends a nudge asking for
// a text-only reply and still offers every tool, so a model that keeps
// calling tools keeps going (#1811). What ends such a stage is the manager's
// turn budget, which counts step_finish events on the stream (#1652); the cap
// stays because a model that heeds the nudge ends there on its own.
const openCodeDefaultSteps = 200

// openCodeSubagentAgents are the built-in subagent-mode agents (`opencode
// debug agents` on 2.2.7 lists general and explore as mode "subagent"). Each
// carries a subagent deny of its own, so a subagent cannot start another and
// a stage's steps cap bounds every level below it. 2.x has no subagent_depth:
// it drops the 1.x key without a word, and a subagent was then offered the
// subagent tool again, because the document-level "*" allow is appended after
// the agent's built-in deny (spike #3197 § 2). An agent-level rule is
// appended after the document's, so its deny is the last match.
var openCodeSubagentAgents = []string{"general", "explore"}

// openCodeDefaultTimeout is an endpoint's header and chunk timeout when the
// machine-tier config sets none. A cold prefill of a 131072-token window on
// LM Studio was measured at 76 seconds before the first byte, and LM Studio
// sends no chunk until prefill ends, so both waits need that much and more.
const openCodeDefaultTimeout = 3 * time.Minute

// openCodeMinTimeout rejects a timeout that is almost certainly a unit
// mistake, such as 500ms written for 500s. A bare number never reaches it: the
// machine-tier loader decodes an unquoted 180000 as the string "180000", which
// time.ParseDuration refuses with "missing unit", so the whole opencode: block
// fails to load (TestOpenCodeTimeoutBareNumberFailsTheBlock).
const openCodeMinTimeout = time.Second

// Tool output above either cap is written to a file and the model gets a
// preview, so one command's output cannot fill a local model's window.
// OpenCode 1.18.32 reads these from the config's tool_output block (its
// Truncate service; defaults 2000 lines and 51200 bytes) and applies them to
// every tool's output except read, which reports truncated itself and so is
// skipped by the wrapper. Read is bounded by openCodeReadMaxLines instead,
// through the Nightgauge plugin (gates.js), because 1.18.32 has no config
// key for read's default limit (hard-coded 2000 lines, 50 KB).
//
// A stage on a declared local endpoint gets the tighter set (#2178): a
// local model's tokenizer spends about 50% more tokens on the same bytes
// than Claude's, its window is smaller, and in #1659 leg 1 run 11
// feature-planning's tool results were 74% of its context. The operator can
// override both sets per machine and per stage (config.OpenCodeToolOutput).
const (
	openCodeToolOutputMaxLines = 1000
	openCodeToolOutputMaxBytes = 32 * 1024
	openCodeReadMaxLines       = 2000

	openCodeLocalToolOutputMaxLines = 400
	openCodeLocalToolOutputMaxBytes = 8 * 1024
	openCodeLocalReadMaxLines       = 400
)

// openCodeToolOutputBounds resolves one stage's bounds: the default for its
// endpoint kind, then the machine-wide settings, then the stage's own.
func openCodeToolOutputBounds(settings config.OpenCodeToolOutput, stage string, local bool) config.OpenCodeToolOutputBounds {
	b := config.OpenCodeToolOutputBounds{
		MaxLines:     openCodeToolOutputMaxLines,
		MaxBytes:     openCodeToolOutputMaxBytes,
		ReadMaxLines: openCodeReadMaxLines,
	}
	if local {
		b = config.OpenCodeToolOutputBounds{
			MaxLines:     openCodeLocalToolOutputMaxLines,
			MaxBytes:     openCodeLocalToolOutputMaxBytes,
			ReadMaxLines: openCodeLocalReadMaxLines,
		}
	}
	overlay := func(o config.OpenCodeToolOutputBounds) {
		if o.MaxLines > 0 {
			b.MaxLines = o.MaxLines
		}
		if o.MaxBytes > 0 {
			b.MaxBytes = o.MaxBytes
		}
		if o.ReadMaxLines > 0 {
			b.ReadMaxLines = o.ReadMaxLines
		}
	}
	overlay(settings.OpenCodeToolOutputBounds)
	if o, ok := settings.Stages[stage]; ok {
		overlay(o)
	}
	return b
}

// openCodePlanningExplorationBudget is feature-planning's default
// exploration budget on a local endpoint (#2188): #2186 stated 12 reads in
// the skill, and in live run 16 a local model ignored it for 70 minutes.
const openCodePlanningExplorationBudget = 12

// openCodeExplorationBudget resolves one stage's exploration budget: 0 (off)
// for every stage but feature-planning and for a hosted dispatch; else the
// operator's planning_exploration_budget when set (0 turns it off), else
// the default.
func openCodeExplorationBudget(settings config.OpenCodeToolOutput, stage string, local bool) int {
	if stage != "feature-planning" || !local {
		return 0
	}
	if v := settings.PlanningExplorationBudget; v != nil {
		return max(*v, 0)
	}
	return openCodePlanningExplorationBudget
}

// Compaction settings. keep.tokens (1.x's preserve_recent_tokens) takes the
// bounds opencode 1.18.30 applied to its own default (between 2000 and
// 15000, and at most a quarter of the usable window), computed from the
// limits Nightgauge knows, so the value is explicit and does not move with
// the binary. 2.x has no key for 1.x's tail_turns or prune (2.2.7 drops both).
//
// The compaction threshold of a model with a limit.input is limit.input less
// buffer (1.x's reserved), and of any other model limit.context less its
// output limit. A lower config layer can give a model a limit.input the
// per-run config does not set, and so move the threshold past the loaded
// window. The block of a declared endpoint's model therefore sets limit.input
// to limit.context, and buffer to the output limit, which keeps the
// threshold at limit.context less limit.output. A hosted model's buffer is
// 20000, the most OpenCode's own default reserves.
const (
	openCodeCompactionReservedCap   = 20000
	openCodeCompactionPreserveCap   = 15000
	openCodeCompactionPreserveFloor = 2000
)

// openCodeEndpointNPM is the AI SDK package every endpoint block uses: LM
// Studio and Ollama both serve an OpenAI-compatible API.
const openCodeEndpointNPM = "@ai-sdk/openai-compatible"

// openCodePackagePrefix is how a 2.x provider or model entry names an AI SDK
// npm package: package "aisdk:<npm>" (observed on 2.2.7, which writes the
// 1.x npm key in this form).
const openCodePackagePrefix = "aisdk:"

// openCodeAnthropicKey is the provider key whose one credential is
// ANTHROPIC_API_KEY (ADR-022 § 17).
const openCodeAnthropicKey = "anthropic"

// The anthropic block pins the SDK package and the API root, the values the
// 1.18.30 catalog and its bundled @ai-sdk/anthropic use, so no lower config
// layer can send ANTHROPIC_API_KEY to another server by setting a baseURL of
// its own (ADR-022 § 17).
const (
	openCodeAnthropicNPM     = "@ai-sdk/anthropic"
	openCodeAnthropicBaseURL = "https://api.anthropic.com/v1"
)

// openCodeRunFilesDir is the directory of the run root, outside all four XDG
// directories, where Nightgauge keeps the files the config refers to.
const openCodeRunFilesDir = "nightgauge"

// openCodeEndpointIDs maps an endpoint kind to the provider key its single
// endpoint is dispatched under (ADR-022 § 1): LM Studio's catalog key
// `lmstudio`, and `ollama`, which is not a catalog key.
var openCodeEndpointIDs = map[string]string{
	"lm-studio": "lmstudio",
	"ollama":    "ollama",
}

// OpenCodeEndpoint is a model server the operator runs. It becomes one
// provider block keyed by ID, so several endpoints of one kind are several
// blocks (ADR-022 § Endpoints).
type OpenCodeEndpoint struct {
	// ID is the OpenCode provider key a stage names on -m.
	ID string
	// Provider is the endpoint's kind: lm-studio, ollama or
	// openai-compatible. lm-studio and ollama are labels only for an entry
	// declared in Endpoints (below); they carry no protocol-specific
	// readiness probe there (2026-09-20 scope narrowing) — only the legacy
	// flat-key endpoint keeps the LM-Studio/Ollama-specific probes.
	Provider string
	// BaseURL is the server's API root. It is validated by OpenCodeEndpoints,
	// and it never appears in the config content, an error or the verb's
	// output.
	BaseURL string
	// NonLoopback is true when BaseURL's host is not this machine, so a run
	// on it sends the stage's code over the network.
	NonLoopback bool
	// Limit is the machine-tier override of the limits discovered from the
	// server (resolveLimit): each one it sets wins, except a context
	// above the window the server has loaded. For a declared Endpoints[]
	// entry this is the only source: it is never discovered from the server.
	Limit config.OpenCodeLimit
	// HeaderTimeout and ChunkTimeout bound the waits for the first response
	// byte and between streamed chunks.
	HeaderTimeout time.Duration
	ChunkTimeout  time.Duration
	// ConfigKey is where the endpoint is declared, for messages:
	// "opencode" for the flat machine-tier keys, "opencode.endpoints" for a
	// declared entry.
	ConfigKey string
	// Legacy is true only for the one endpoint the flat machine-tier keys
	// (opencode.provider/.base_url/...) describe. A declared Endpoints[]
	// entry is false, whatever its Provider label: the readiness probe and
	// the provider-block builder both key off this, not off Provider,
	// because openai-compatible is the only kind a declared entry gets a
	// protocol-specific behavior for, and it gets none (ADR-022
	// § Endpoints).
	Legacy bool
	// AllowLAN, APIKeyEnv, SelfHosted, MaxConcurrency and Models are the
	// declared entry's own fields (config.OpenCodeEndpointConfig), unset for
	// the legacy endpoint.
	AllowLAN       bool
	APIKeyEnv      string
	SelfHosted     *bool
	MaxConcurrency int
	Models         []config.OpenCodeEndpointModel
}

// openCodeEndpointIDRE is a declared endpoint's id syntax (ADR-022
// § Endpoints): lowercase letters, digits and -, at most 32 characters,
// never starting with -.
var openCodeEndpointIDRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

// OpenCodeEndpoints returns every endpoint the machine-tier `opencode:` block
// declares: the one its flat keys describe (if any), then each entry of
// Endpoints, in declared order. A block that declares a server it cannot
// describe fully is an error, and so is a base_url that is not an http or
// https URL, that carries credentials, or that is on the local network
// without an explicit opt-in. Limits for the flat endpoint are resolved when
// a stage dispatches to it (resolveLimit); a declared entry's limits are
// never discovered, only the machine-tier value it sets.
func OpenCodeEndpoints(cfg config.OpenCodeConfig) ([]OpenCodeEndpoint, error) {
	var endpoints []OpenCodeEndpoint
	legacy, err := openCodeLegacyEndpoint(cfg)
	if err != nil {
		return nil, err
	}
	if legacy != nil {
		endpoints = append(endpoints, *legacy)
	}
	seen := map[string]string{} // id -> where it was declared, for the collision message
	if legacy != nil {
		seen[legacy.ID] = legacy.ConfigKey
	}
	for i, entry := range cfg.Endpoints {
		ep, err := openCodeDeclaredEndpoint(entry, i)
		if err != nil {
			return nil, err
		}
		if where, dup := seen[ep.ID]; dup {
			return nil, fmt.Errorf("opencode.endpoints[%d].id %q collides with the endpoint %s already declares: every endpoint id must be unique", i, ep.ID, where)
		}
		seen[ep.ID] = ep.ConfigKey
		endpoints = append(endpoints, ep)
	}
	return endpoints, nil
}

// openCodeLegacyEndpoint builds the single endpoint the flat machine-tier
// keys describe, or nil when none of them is set.
func openCodeLegacyEndpoint(cfg config.OpenCodeConfig) (*OpenCodeEndpoint, error) {
	declared := cfg.Provider != "" || cfg.BaseURL != "" || cfg.Limit != (config.OpenCodeLimit{}) ||
		cfg.Timeouts != (config.OpenCodeTimeouts{})
	if !declared {
		return nil, nil
	}
	const key = "opencode"
	if cfg.Provider == "" {
		return nil, fmt.Errorf("%s.provider is not set: %s.base_url, .limit and .timeouts describe a model server, and %s.provider names its kind, lm-studio or ollama", key, key, key)
	}
	id, ok := openCodeEndpointIDs[cfg.Provider]
	if !ok {
		return nil, fmt.Errorf("%s.provider %q is not a model server kind the opencode adapter supports: set lm-studio or ollama", key, cfg.Provider)
	}
	nonLoopback, err := openCodeCheckBaseURL(cfg.BaseURL, key, id)
	if err != nil {
		return nil, err
	}
	header, err := openCodeTimeout(cfg.Timeouts.Header.Duration(), key+".timeouts.header")
	if err != nil {
		return nil, err
	}
	chunk, err := openCodeTimeout(cfg.Timeouts.Chunk.Duration(), key+".timeouts.chunk")
	if err != nil {
		return nil, err
	}
	return &OpenCodeEndpoint{
		ID:            id,
		Provider:      cfg.Provider,
		BaseURL:       cfg.BaseURL,
		NonLoopback:   nonLoopback,
		Limit:         cfg.Limit,
		HeaderTimeout: header,
		ChunkTimeout:  chunk,
		ConfigKey:     key,
		Legacy:        true,
	}, nil
}

// openCodeDeclaredEndpoint validates and builds one opencode.endpoints[i]
// entry (ADR-022 § Endpoints).
func openCodeDeclaredEndpoint(entry config.OpenCodeEndpointConfig, i int) (OpenCodeEndpoint, error) {
	key := fmt.Sprintf("opencode.endpoints[%d]", i)
	if entry.ID == "" {
		return OpenCodeEndpoint{}, fmt.Errorf("%s.id is not set: name the instance, such as lmstudio or lmstudio-remote", key)
	}
	if !openCodeEndpointIDRE.MatchString(entry.ID) {
		return OpenCodeEndpoint{}, fmt.Errorf("%s.id %q is not valid: an id is lowercase letters, digits and -, at most 32 characters, and must not start with -", key, entry.ID)
	}
	if err := openCodeReservedIDRefusal(entry.ID, entry.Provider, key); err != nil {
		return OpenCodeEndpoint{}, err
	}
	switch entry.Provider {
	case "lm-studio", "ollama", "openai-compatible":
	default:
		return OpenCodeEndpoint{}, fmt.Errorf("%s.provider %q is not lm-studio, ollama or openai-compatible", key, entry.Provider)
	}
	nonLoopback, err := openCodeCheckBaseURL(entry.BaseURL, key, entry.ID)
	if err != nil {
		return OpenCodeEndpoint{}, err
	}
	if nonLoopback {
		if !entry.AllowLAN {
			return OpenCodeEndpoint{}, fmt.Errorf("%s.base_url (endpoint %s) is not on this machine: set %s.allow_lan: true to allow a model server on your local network, or use a loopback address", key, entry.ID, key)
		}
		if err := openCodePrivateNetworkRefusal(entry.BaseURL, key, entry.ID); err != nil {
			return OpenCodeEndpoint{}, err
		}
	}
	if entry.SelfHosted != nil && !*entry.SelfHosted && openCodeLocalPricedIDs[entry.ID] {
		return OpenCodeEndpoint{}, fmt.Errorf(
			"%s.id %q is marked self_hosted: false, but cost pricing reads the %s key as a model server you run and would price its stages at $0: give an endpoint that forwards to a hosted service another id",
			key, entry.ID, entry.ID)
	}
	if entry.Limit.Context <= 0 || entry.Limit.Output <= 0 {
		return OpenCodeEndpoint{}, fmt.Errorf(
			"%s.limit.context and .limit.output are not both set for endpoint %s: a declared endpoint is never probed for the context it has loaded (2026-09-20 scope narrowing), so its limits must be declared",
			key, entry.ID)
	}
	if entry.Limit.Context < 0 || entry.Limit.Output < 0 {
		return OpenCodeEndpoint{}, fmt.Errorf("%s.limit is negative for endpoint %s", key, entry.ID)
	}
	header, err := openCodeTimeout(entry.Timeouts.Header.Duration(), key+".timeouts.header")
	if err != nil {
		return OpenCodeEndpoint{}, err
	}
	chunk, err := openCodeTimeout(entry.Timeouts.Chunk.Duration(), key+".timeouts.chunk")
	if err != nil {
		return OpenCodeEndpoint{}, err
	}
	return OpenCodeEndpoint{
		ID:             entry.ID,
		Provider:       entry.Provider,
		BaseURL:        entry.BaseURL,
		NonLoopback:    nonLoopback,
		Limit:          entry.Limit,
		HeaderTimeout:  header,
		ChunkTimeout:   chunk,
		ConfigKey:      key,
		Legacy:         false,
		AllowLAN:       entry.AllowLAN,
		APIKeyEnv:      entry.APIKeyEnv,
		SelfHosted:     entry.SelfHosted,
		MaxConcurrency: entry.MaxConcurrency,
		Models:         entry.Models,
	}, nil
}

// openCodeLocalPricedIDs are the provider keys cost pricing
// (tokens.CalculateCostFor) reads as a local provider without consulting the
// machine-tier config, so an endpoint with one of these ids cannot be marked
// as forwarding to a hosted service (#1679).
var openCodeLocalPricedIDs = map[string]bool{"lmstudio": true, "ollama": true}

// openCodeReservedIDRefusal refuses an id that collides with a provider key
// OpenCode's bundled catalog (openCodeCatalogEnv, captured from the
// max-tested binary, ADR-022 § 20) already uses: OpenCode merges a config
// provider block into the catalog provider of the same key, and whatever the
// block does not override is kept, credential bindings included (ADR-022
// § Endpoints). The one exception is "lmstudio" on a lm-studio entry: that
// catalog entry is LM Studio itself, and the only binding it hands on
// (LMSTUDIO_API_KEY) is cut by the complete block every declared endpoint
// gets.
func openCodeReservedIDRefusal(id, provider, key string) error {
	if _, reserved := openCodeCatalogEnv[id]; !reserved {
		return nil
	}
	if id == "lmstudio" && provider == "lm-studio" {
		return nil
	}
	return fmt.Errorf(
		"%s.id %q is a provider key OpenCode's bundled catalog already uses: OpenCode would merge this endpoint's block into that catalog entry and keep whatever the block does not override, credential bindings included, which could send the catalog provider's own API key to this endpoint. Choose a different id",
		key, id)
}

// openCodePrivateNetworkRefusal refuses a non-loopback base_url whose host is
// not a private-network address (RFC 1918, or an IPv6 unique-local address):
// allow_lan permits a model server on the operator's own local network, not a
// public or documentation address (ADR-022 § Endpoints). Nothing is resolved:
// a host that is not a literal IP address cannot be judged, so it is refused
// too.
func openCodePrivateNetworkRefusal(rawURL, key, id string) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("%s.base_url (endpoint %s) is not a valid URL", key, id)
	}
	ip := net.ParseIP(u.Hostname())
	if ip == nil || !ip.IsPrivate() {
		return fmt.Errorf(
			"%s.base_url (endpoint %s) is on the local network, but its host is not a private-network address (RFC 1918, or an IPv6 unique-local address): allow_lan permits a model server on your own network, not a public or documentation address",
			key, id)
	}
	return nil
}

// openCodeCheckBaseURL validates an endpoint's base URL and reports whether
// its host is somewhere other than this machine. The URL is never quoted in
// an error: the machine-tier config is the only place an endpoint's address
// may appear (ADR-022 § Endpoints), so an error names the endpoint instead.
func openCodeCheckBaseURL(raw, key, id string) (nonLoopback bool, err error) {
	name := fmt.Sprintf("%s.base_url (endpoint %s)", key, id)
	if raw == "" {
		return false, fmt.Errorf("%s is not set: name the server's OpenAI-compatible API root, such as http://127.0.0.1:1234/v1 for LM Studio", name)
	}
	if strings.IndexFunc(raw, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return false, fmt.Errorf("%s contains whitespace or a control character", name)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false, fmt.Errorf("%s is not a valid URL", name)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false, fmt.Errorf("%s must be an http or https URL", name)
	}
	if u.User != nil {
		return false, fmt.Errorf("%s must not carry a user name or password: a credential in the URL would reach every request and every error that quotes it", name)
	}
	if u.Opaque != "" || u.Hostname() == "" {
		return false, fmt.Errorf("%s must name a host", name)
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return false, fmt.Errorf("%s must not carry a query or fragment: OpenCode appends the API path to it", name)
	}
	return !openCodeIsLoopbackHost(u.Hostname()), nil
}

// openCodeIsLoopbackHost reports whether host is this machine: a loopback
// address or the name localhost. Nothing is resolved, so the answer never
// depends on the network.
func openCodeIsLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// openCodeTimeout is d, or the default when d is zero.
func openCodeTimeout(d time.Duration, key string) (time.Duration, error) {
	if d == 0 {
		return openCodeDefaultTimeout, nil
	}
	if d < openCodeMinTimeout {
		return 0, fmt.Errorf("%s is %s, under a second: write it as a duration with a unit, such as 3m", key, d)
	}
	return d, nil
}

// OpenCodeConfigInput is what BuildOpenCodeConfig builds a run's config from.
type OpenCodeConfigInput struct {
	// Run is the dispatch: its Model, MaxTurns and MaxTokens decide the
	// content; Stage and WorktreeDir name it.
	Run RunOptions
	// Endpoints are the model servers the operator runs (OpenCodeEndpoints).
	Endpoints []OpenCodeEndpoint
	// ToolOutput is the machine tier's tool-output bounds (#2178); its zero
	// value keeps the defaults.
	ToolOutput config.OpenCodeToolOutput
	// Snapshot, LSP and Formatter are ADR-022 § 12's settings.
	Snapshot  bool
	LSP       bool
	Formatter bool
	// RunRoot is the run's root (OpenCodeRunRoot). The content refers to
	// files in it, so it must be an absolute path.
	RunRoot string
	// Lookup reads the environment the provider's credential comes from.
	Lookup func(string) (string, bool)
	// Repository is what the stage is given from its repository: the
	// steering and the MCP servers (codexprovision.ProvisionOpenCode, which
	// PrepareOpenCodeRun reads). Its zero value gives none.
	Repository codexprovision.OpenCodeProvision
	// Discover returns the descriptor of model, a "<key>/<id>", on the
	// declared endpoint ep: the default source of the endpoint's limits
	// (resolveLimit). OpenCodeConfigInputFor sets it to
	// openCodeLocalDiscovery; nil discovers nothing, so only the machine-tier
	// override describes a model.
	Discover func(ep OpenCodeEndpoint, model string) (models.LocalDescriptor, error)
	// BinDir is the running nightgauge binary's directory (NIGHTGAUGE_BIN's
	// dir), part of the permission map's external_directory allow-list
	// (openCodePermissionMap, #1638). Resolved by the caller (OpenCodeBinDir)
	// rather than read here, because BuildOpenCodeConfig is pure and
	// os.Executable reads process state, not this input; OpenCodeConfigInputFor
	// deliberately leaves it "" (see its own doc comment) — PrepareOpenCodeRun
	// sets it from OpenCodeRunRequest.BinDir after that call returns.
	BinDir string
	// StageBinDir is the directory of the stage's own copy of the binary,
	// OpenCodeStageBinDir(RunRoot) (#3688). The edit and write maps deny it;
	// it is not on the external_directory allow-list. "" denies nothing.
	StageBinDir string
}

// OpenCodeConfigInputFor is the input a dispatch of run gets on a machine
// whose `opencode:` block is settings, in the root runRoot.
func OpenCodeConfigInputFor(settings config.OpenCodeConfig, run RunOptions, runRoot string, lookup func(string) (string, bool)) (OpenCodeConfigInput, error) {
	endpoints, err := OpenCodeEndpoints(settings)
	if err != nil {
		return OpenCodeConfigInput{}, err
	}
	orDefault := func(v *bool, def bool) bool {
		if v == nil {
			return def
		}
		return *v
	}
	return OpenCodeConfigInput{
		Run:        run,
		Endpoints:  endpoints,
		ToolOutput: settings.ToolOutput,
		Snapshot:   orDefault(settings.Snapshot, false),
		LSP:        orDefault(settings.LSP, true),
		Formatter:  orDefault(settings.Formatter, true),
		RunRoot:    runRoot,
		Lookup:     lookup,
		Discover:   openCodeLocalDiscovery,
		// Derived from runRoot alone, so it is as reproducible as the rest.
		StageBinDir: OpenCodeStageBinDir(runRoot),
		// BinDir is left empty here deliberately: this constructor is called
		// directly by tests (and by the doctor's catalog probe) that need
		// BuildOpenCodeConfig's output to stay reproducible across machines, which os.Executable() is not (it
		// names whatever binary is running — a `go test` temp binary in a
		// test process). PrepareOpenCodeRun, the one production path, sets it
		// from OpenCodeRunRequest.BinDir after this call returns.
	}, nil
}

// openCodeLocalDiscovery is the descriptor of model on the declared endpoint
// ep, discovered from the server at the endpoint's base URL once per process
// (models.ResolveLocal), or what a test binary swapped in for it
// (SwapOpenCodeLocalDiscoveryForTest).
func openCodeLocalDiscovery(ep OpenCodeEndpoint, model string) (models.LocalDescriptor, error) {
	return openCodeLocalDiscoveryContext(context.Background(), ep, model)
}

// openCodeLocalDiscoveryContext is openCodeLocalDiscovery that stops waiting
// when ctx is done (models.ResolveLocalContext).
func openCodeLocalDiscoveryContext(ctx context.Context, ep OpenCodeEndpoint, model string) (models.LocalDescriptor, error) {
	openCodeLocalDiscoveryMu.RLock()
	override := openCodeLocalDiscoveryOverride
	openCodeLocalDiscoveryMu.RUnlock()
	if override != nil {
		return override(ep, model)
	}
	return models.ResolveLocalContext(ctx, "opencode", model, models.LocalEndpoint{ID: ep.ID, Provider: ep.Provider, BaseURL: ep.BaseURL})
}

var (
	openCodeLocalDiscoveryMu       sync.RWMutex
	openCodeLocalDiscoveryOverride func(OpenCodeEndpoint, string) (models.LocalDescriptor, error)
)

// SwapOpenCodeLocalDiscoveryForTest makes every dispatch's discovery answer
// with f until the returned function restores it, so no test asks a model
// server it does not run. nil restores the real discovery.
func SwapOpenCodeLocalDiscoveryForTest(f func(ep OpenCodeEndpoint, model string) (models.LocalDescriptor, error)) (restore func()) {
	openCodeLocalDiscoveryMu.Lock()
	prev := openCodeLocalDiscoveryOverride
	openCodeLocalDiscoveryOverride = f
	openCodeLocalDiscoveryMu.Unlock()
	return func() {
		openCodeLocalDiscoveryMu.Lock()
		openCodeLocalDiscoveryOverride = prev
		openCodeLocalDiscoveryMu.Unlock()
	}
}

// OpenCodeRunConfig is a built per-run config.
type OpenCodeRunConfig struct {
	// Content is OPENCODE_CONFIG_CONTENT.
	Content string
	// Files are what Content refers to, by absolute path under the run root:
	// the dispatched endpoint's base URL and the baseline steering. Each is
	// written with mode 0600 before the spawn.
	Files map[string]string
	// NonLoopback is false only when the stage dispatches to a declared
	// endpoint whose base URL is on this machine. A hosted provider's model
	// runs elsewhere, so it is true for every other dispatch.
	NonLoopback bool
	// Warnings are what the config changed from the machine-tier config,
	// such as a context limit clamped to the server's loaded window.
	// PrepareOpenCodeRun prints each on stderr.
	Warnings []string
	// ReadMaxLines is the most lines one read returns (#2178).
	// PrepareOpenCodeRun hands it to the Nightgauge plugin in
	// opencodeplugin.EnvReadMaxLines.
	ReadMaxLines int
	// ExplorationBudget is how many exploration tool calls the stage may
	// make (#2188), 0 for none; PrepareOpenCodeRun hands it to the plugin in
	// opencodeplugin.EnvExplorationBudget.
	ExplorationBudget int
}

// The JSON shape of OPENCODE_CONFIG_CONTENT: OpenCode 2.x's native config
// document. Every key is one opencode 2.2.7 keeps when it loads the document,
// read back from `opencode debug config --standalone` (spike #3197 § 2).
// 2.x drops an unknown key, a 1.x key it does not translate and a value of
// the wrong type without a word and exits 0, so a misspelled key here would
// silently do nothing: validateOpenCodeConfigDocument
// (opencode_config_validate.go) decodes the final text back into this type
// with unknown fields refused before any dispatch.
type openCodeConfigJSON struct {
	Model        openCodeModelRefJSON            `json:"model"`
	DefaultAgent string                          `json:"default_agent"`
	Policies     []openCodeRuleJSON              `json:"policies"`
	Providers    map[string]openCodeProviderJSON `json:"providers"`
	Agents       map[string]openCodeAgentJSON    `json:"agents"`
	Compaction   openCodeCompactionJSON          `json:"compaction"`
	ToolOutput   openCodeToolOutputJSON          `json:"tool_output"`
	Share        string                          `json:"share"`
	Update       string                          `json:"update"`
	Snapshots    bool                            `json:"snapshots"`
	LSP          bool                            `json:"lsp"`
	Formatter    bool                            `json:"formatter"`
	// MCP's servers are keyed by server name. OPENCODE_CONFIG_CONTENT wins
	// over a lower layer for the servers it names; a lower layer can still
	// add a server of its own, which the project-config tamper gate closes
	// (#1638).
	MCP          openCodeMcpJSON `json:"mcp"`
	Instructions []string        `json:"instructions"`
	// Skills is the list of remote skill sources: always empty.
	Skills []string `json:"skills"`
	// Permissions is the ADR-022 § 9 rule list derived from
	// in.Run.AllowedTools (openCodePermissionRules over openCodePermissionMap,
	// opencode_guard.go, #1638): every action explicit, never "ask".
	Permissions []openCodeRuleJSON `json:"permissions"`
	// Plugins is set by addNightgaugePluginToConfig (opencode.go), never by
	// the builder: plugin identity is #1635's.
	Plugins []string `json:"plugins,omitempty"`
}

// openCodeMcpJSON is 2.x's mcp block: the servers sit under servers, where
// 1.x keyed them at the top of mcp (2.2.7 writes the 1.x form this way).
type openCodeMcpJSON struct {
	Servers map[string]openCodeMcpServerJSON `json:"servers,omitempty"`
}

// openCodeMcpServerJSON is one 2.x MCP server: codexprovision's
// OpenCodeMcpServer with 1.x's enabled written as 2.x's disabled.
type openCodeMcpServerJSON struct {
	Type        string            `json:"type"`
	Command     []string          `json:"command,omitempty"`
	Cwd         string            `json:"cwd,omitempty"`
	Environment map[string]string `json:"environment,omitempty"`
	URL         string            `json:"url,omitempty"`
	Headers     map[string]string `json:"headers,omitempty"`
	// OAuth is false for every remote server and nil for a local one (see
	// codexprovision.OpenCodeMcpServer.OAuth).
	OAuth    *bool `json:"oauth,omitempty"`
	Disabled bool  `json:"disabled"`
}

// openCodeMcp writes the checked servers in 2.x's shape.
func openCodeMcp(servers map[string]codexprovision.OpenCodeMcpServer) openCodeMcpJSON {
	out := openCodeMcpJSON{Servers: make(map[string]openCodeMcpServerJSON, len(servers))}
	for name, s := range servers {
		out.Servers[name] = openCodeMcpServerJSON{
			Type: s.Type, Command: s.Command, Cwd: s.Cwd, Environment: s.Environment,
			URL: s.URL, Headers: s.Headers, OAuth: s.OAuth, Disabled: !s.Enabled,
		}
	}
	return out
}

// openCodeModelRefJSON names a model: 2.x takes {providerID, model} where
// 1.x took "provider/model".
type openCodeModelRefJSON struct {
	ProviderID string `json:"providerID"`
	Model      string `json:"model"`
}

// openCodeRuleJSON is one 2.x permission or policy rule. 2.x applies the
// LAST rule whose action and resource match, so order carries meaning.
type openCodeRuleJSON struct {
	Action   string `json:"action"`
	Resource string `json:"resource"`
	Effect   string `json:"effect"`
}

type openCodeAgentJSON struct {
	Model openCodeModelRefJSON `json:"model"`
	Steps int                  `json:"steps,omitempty"`
	// Disabled is written on every agent, false included, so a lower layer
	// cannot disable or enable a built-in agent the content names.
	Disabled bool `json:"disabled"`
	// Permissions is appended after the document's own list for this agent:
	// the subagent deny on every agent in openCodeSubagentAgents.
	Permissions []openCodeRuleJSON `json:"permissions,omitempty"`
}

// openCodeCompactionJSON is 2.x's compaction policy. 1.x's prune and
// tail_turns have no 2.x key: 2.2.7 drops both, so they are not written.
type openCodeCompactionJSON struct {
	Auto bool                       `json:"auto"`
	Keep openCodeCompactionKeepJSON `json:"keep"`
	// Buffer is what 1.x called reserved: the tokens kept free below the
	// model's input limit.
	Buffer int `json:"buffer"`
}

// openCodeCompactionKeepJSON is what compaction keeps verbatim: 1.x's
// preserve_recent_tokens.
type openCodeCompactionKeepJSON struct {
	Tokens int `json:"tokens"`
}

type openCodeToolOutputJSON struct {
	MaxLines int `json:"max_lines"`
	MaxBytes int `json:"max_bytes"`
}

// openCodeProviderJSON is a provider block. A declared endpoint's block is
// complete (ADR-022 § Endpoints): env [] and an apiKey that is "" or a
// {env:...} reference to its api_key_env, so no other environment variable
// binds to the endpoint, whatever the catalog says about its key. The
// anthropic block pins the SDK package, the API root and the key reference,
// and leaves env unset.
type openCodeProviderJSON struct {
	Package  string                       `json:"package"`
	Env      *[]string                    `json:"env,omitempty"`
	Settings openCodeProviderSettingsJSON `json:"settings"`
	Models   map[string]openCodeModelJSON `json:"models"`
}

// openCodeProviderSettingsJSON is what 1.x called a provider's options. The
// timeouts are an endpoint's alone.
type openCodeProviderSettingsJSON struct {
	BaseURL       string `json:"baseURL"`
	APIKey        string `json:"apiKey"`
	HeaderTimeout int64  `json:"headerTimeout,omitempty"`
	ChunkTimeout  int64  `json:"chunkTimeout,omitempty"`
}

// openCodeModelJSON is a model entry. Its modelID is the model name OpenCode
// sends, and its package the SDK package it loads for the model, both in
// place of the provider block's, so the entry pins both: a lower layer's own
// modelID or package for the model loses to this one. An anthropic entry
// carries those two pins and nothing else, so the catalog's limits, options
// and headers for the model still apply. That does not close a lower layer's
// own body or settings on the entry (see the file header comment and #1638).
type openCodeModelJSON struct {
	ModelID      string                    `json:"modelID"`
	Package      string                    `json:"package"`
	Limit        *openCodeLimitJSON        `json:"limit,omitempty"`
	Capabilities *openCodeCapabilitiesJSON `json:"capabilities,omitempty"`
	// Variants carries an operator-declared endpoint model's variant ids
	// (config.OpenCodeEndpointModel.Variants, #1678), each as {id}: 2.x
	// takes a list of objects, and a list of strings makes 2.2.7 drop the
	// whole provider block. #1643's --variant mapping reads it.
	Variants []openCodeVariantJSON `json:"variants,omitempty"`
	// Body is merged into every request body for the model: the operator's
	// request_options for the dispatched stage (1.x's model options).
	Body map[string]any `json:"body,omitempty"`
}

// openCodeCapabilitiesJSON is a model's capabilities: 1.x's tool_call is
// capabilities.tools.
type openCodeCapabilitiesJSON struct {
	Tools bool `json:"tools"`
}

// openCodeVariantJSON is one model variant.
type openCodeVariantJSON struct {
	ID string `json:"id"`
}

// openCodeLimitJSON is a model's limits. Input is always set, to Context:
// see the compaction settings for why.
type openCodeLimitJSON struct {
	Context int `json:"context"`
	Input   int `json:"input"`
	Output  int `json:"output"`
}

// openCodeModelRef splits a "provider/model" dispatch into a 2.x model ref.
func openCodeModelRef(model string) openCodeModelRefJSON {
	key, modelID, _ := strings.Cut(model, "/")
	return openCodeModelRefJSON{ProviderID: key, Model: modelID}
}

// openCodeVariants writes declared variant ids as 2.x variant objects.
func openCodeVariants(ids []string) []openCodeVariantJSON {
	if len(ids) == 0 {
		return nil
	}
	out := make([]openCodeVariantJSON, 0, len(ids))
	for _, id := range ids {
		out = append(out, openCodeVariantJSON{ID: id})
	}
	return out
}

// openCodePermissionRules translates the ADR-022 § 9 permission map into a
// 2.x rule list, mechanically and in order: one rule per top-level key in
// field order, a string value as the rule for resource "*", an object as one
// rule per pattern in insertion order. The map is already keyed on the 2.x
// action names (#3304), so each key is its rule's action unchanged.
func openCodePermissionRules(p *openCodePermissionJSON) ([]openCodeRuleJSON, error) {
	raw, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if _, err := dec.Token(); err != nil { // {
		return nil, err
	}
	var rules []openCodeRuleJSON
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, _ := tok.(string)
		action := key
		next, err := dec.Token()
		if err != nil {
			return nil, err
		}
		switch v := next.(type) {
		case string:
			rules = append(rules, openCodeRuleJSON{Action: action, Resource: openCodeAnyResource, Effect: v})
		case json.Delim:
			if v != '{' {
				return nil, fmt.Errorf("permission %q: unexpected %v", key, v)
			}
			for dec.More() {
				pat, err := dec.Token()
				if err != nil {
					return nil, err
				}
				eff, err := dec.Token()
				if err != nil {
					return nil, err
				}
				pattern, _ := pat.(string)
				effect, ok := eff.(string)
				if !ok {
					return nil, fmt.Errorf("permission %q pattern %q: effect is not a string", key, pattern)
				}
				rules = append(rules, openCodeRuleJSON{Action: action, Resource: pattern, Effect: effect})
			}
			if _, err := dec.Token(); err != nil { // }
				return nil, err
			}
		default:
			return nil, fmt.Errorf("permission %q: unexpected value %v", key, next)
		}
	}
	return rules, nil
}

// BuildOpenCodeConfig builds the per-run config for in.Run. It reads no file
// and no environment beyond in.Lookup, but it is not pure: for a declared
// endpoint's model it always calls in.Discover, which queries the endpoint
// over HTTP (even when a machine-tier limit overrides what it reports), so
// the result can depend on what that server says. With in.Discover nil the
// same input gives the same bytes.
//
// It sets:
//
//   - model, and every agent's model (the title agent's is 1.x's
//     small_model), to the dispatched model as {providerID, model}, and
//     default_agent to build, so no request carrying the stage's prompt or
//     transcript names another model (ADR-022 § 15). That pins the model
//     string OpenCode looks up; it does not pin what is sent over the wire
//     for it (see the file header comment and #1638);
//   - policies: provider.use denied for "*", then allowed for the dispatched
//     provider key alone, so OpenCode loads no other provider from
//     credentials the stage keeps for its tools (the forge tokens, AWS and
//     Google Cloud) and not its own free one;
//   - the dispatched provider's block: a complete block for a declared
//     endpoint, keyed by the endpoint's id, with its limits
//     (resolveLimit: the machine-tier override, else the
//     descriptor in.Discover discovers from the server), timeouts and tool
//     calls, or the anthropic block, with its SDK package, API root and key
//     reference; in either, the dispatched model's entry pins the modelID
//     OpenCode sends and the package that sends it;
//   - steps on the build, plan, general and explore agents; a subagent deny
//     on every agent in openCodeSubagentAgents, in place of 1.x's
//     subagent_depth; the title agent disabled;
//   - compaction, tool_output, share "disabled", update "disable",
//     snapshots, lsp and formatter, and empty skills;
//   - instructions: the repository's steering files, then the file in the run
//     root the baseline steering is written to (openCodeInstructionEntries),
//     never a URL; and mcp, the pipeline's MCP servers
//     (openCodeCheckMcpServers);
//   - permissions: the ADR-022 § 9 map derived from in.Run.AllowedTools and
//     in.BinDir (openCodePermissionMap, opencode_guard.go, #1638), as a rule
//     list (openCodePermissionRules) — every action explicit, never "ask".
//
// The document passes validateOpenCodeConfigDocument before it is returned.
//
// It refuses a model the adapter cannot dispatch; an anthropic/ model while
// ANTHROPIC_API_KEY is unset and a platform provider's model
// (OpenCodeCredentialRefusal); a provider key that is neither a declared
// endpoint nor a provider OpenCode's bundled catalog knows, a local one
// included; an anthropic model whose entry it cannot pin: one the bundled
// catalog does not list, or a fast-mode entry (openCodeAnthropicModelRefusal);
// an endpoint model whose limits neither the override nor discovery gives; a
// repository instructions entry or MCP server it cannot write safely; and
// content holding a {env:NAME} whose variable holds a value OpenCode cannot
// paste into its config text (openCodeUnpastableRefs), ANTHROPIC_API_KEY's
// included.
func BuildOpenCodeConfig(in OpenCodeConfigInput) (OpenCodeRunConfig, error) {
	if in.Lookup == nil {
		return OpenCodeRunConfig{}, errors.New("opencode config: no environment to check the provider's credential against")
	}
	model, err := OpenCodeModelArg(in.Run.Model)
	if err != nil {
		return OpenCodeRunConfig{}, err
	}
	// OpenCode substitutes {env:NAME} and {file:path} in the config text
	// before it parses it, so a brace in the model id could read a secret
	// into the model name a request sends.
	if strings.ContainsAny(model, "{}") {
		return OpenCodeRunConfig{}, fmt.Errorf("model %q is refused: OpenCode substitutes {env:...} and {file:...} references in its config, so a model id may not contain a brace", model)
	}
	if err := OpenCodeCredentialRefusal(model, in.Lookup); err != nil {
		return OpenCodeRunConfig{}, err
	}
	if err := openCodeCheckRunRoot(in.RunRoot); err != nil {
		return OpenCodeRunConfig{}, err
	}
	key, modelID, _ := strings.Cut(model, "/")

	// A hosted provider's model runs on its servers; only a declared endpoint
	// on this machine keeps the stage here.
	built := OpenCodeRunConfig{NonLoopback: true}
	providers := map[string]openCodeProviderJSON{}
	var known *config.OpenCodeLimit // the dispatched model's limits, when Nightgauge knows them
	onEndpoint := false             // the stage runs on a declared (operator-run) endpoint
	_, catalogKey := openCodeCatalogEnv[key]
	switch ep, declared := findOpenCodeEndpoint(in.Endpoints, key); {
	case declared:
		limit, warnings, err := ep.dispatchLimit(model, modelID, in.Run.MaxTokens, in.Discover)
		if err != nil {
			return OpenCodeRunConfig{}, err
		}
		built.Warnings = warnings
		file := openCodeEndpointURLFile(in.RunRoot, ep.ID)
		entry := openCodeEndpointModel(modelID, limit, openCodeDeclaredVariants(ep.Models, modelID))
		entry.Body = openCodeRequestOptions(ep.Models, modelID, in.Run.Stage)
		providers[ep.ID] = openCodeEndpointProvider(ep, file, map[string]openCodeModelJSON{modelID: entry})
		built.Files = map[string]string{file: ep.BaseURL}
		built.NonLoopback = ep.NonLoopback
		known = &limit
		onEndpoint = true

		// Every other declared endpoint also gets a complete provider block,
		// keyed by its own id, so a future dispatch can name any of them on
		// -m without rebuilding the config (#1679, ADR-022 § Endpoints:
		// "Nightgauge injects one provider block per endpoint"). This runs
		// only when the dispatch itself lands on a declared local endpoint:
		// a dispatch to a hosted provider (anthropic, or any other catalog
		// key) injects that provider's block alone (TestOpenCodeConfigPins
		// EveryModel) — policies already narrow OpenCode to the
		// dispatched key regardless, but the config text itself carries no
		// other provider while the stage's tools hold the forge and cloud
		// credentials a hosted dispatch runs with.
		for _, other := range in.Endpoints {
			if other.ID == ep.ID {
				continue
			}
			file := openCodeEndpointURLFile(in.RunRoot, other.ID)
			otherModels := map[string]openCodeModelJSON{}
			for _, m := range other.Models {
				otherModels[m.ID] = openCodeEndpointModel(m.ID, other.Limit, m.Variants)
			}
			providers[other.ID] = openCodeEndpointProvider(other, file, otherModels)
			built.Files[file] = other.BaseURL
		}
	case openCodeIsLocalKey(model):
		return OpenCodeRunConfig{}, fmt.Errorf(
			"model %q names provider key %q, a model server you run, but the machine-tier opencode: config declares no endpoint with that id, so its limits are unknown: LM Studio reports a context limit of 0, and OpenCode never compacts a session whose limit is 0. "+
				"Set opencode.provider and opencode.base_url in %s; the limits are discovered from the server, and opencode.limit.context and opencode.limit.output override them. See docs/SETTINGS_ARCHITECTURE.md",
			model, key, config.MachineConfigFile())
	case !catalogKey:
		return OpenCodeRunConfig{}, fmt.Errorf(
			"model %q names provider key %q, which is neither an endpoint the machine-tier opencode: config declares nor a provider OpenCode's bundled catalog knows, so only a config Nightgauge does not build (the repository's opencode.json or your own OpenCode config) could define it, with a base URL and limits Nightgauge never checked: a missing or 0 context limit means OpenCode never compacts the session. "+
				"Dispatch to the endpoint your opencode: block declares (its id is lmstudio for provider lm-studio and ollama for provider ollama), or name a provider OpenCode knows. See docs/SETTINGS_ARCHITECTURE.md",
			model, key)
	case key == openCodeAnthropicKey:
		if err := openCodeAnthropicModelRefusal(model, modelID); err != nil {
			return OpenCodeRunConfig{}, err
		}
		providers[key] = openCodeProviderJSON{
			Package: openCodePackagePrefix + openCodeAnthropicNPM,
			Settings: openCodeProviderSettingsJSON{
				BaseURL: openCodeAnthropicBaseURL,
				APIKey:  "{env:ANTHROPIC_API_KEY}",
			},
			Models: map[string]openCodeModelJSON{
				modelID: {ModelID: modelID, Package: openCodePackagePrefix + openCodeAnthropicNPM},
			},
		}
	}

	instructions, steering, err := openCodeInstructionEntries(in.Repository, in.RunRoot)
	if err != nil {
		return OpenCodeRunConfig{}, err
	}
	for path, content := range steering {
		if built.Files == nil {
			built.Files = map[string]string{}
		}
		built.Files[path] = content
	}
	mcp, err := openCodeCheckMcpServers(in.Repository.MCP)
	if err != nil {
		return OpenCodeRunConfig{}, err
	}

	steps := in.Run.MaxTurns
	if steps <= 0 {
		steps = openCodeDefaultSteps
	}
	ref := openCodeModelRef(model)
	agents := map[string]openCodeAgentJSON{
		"build":      {Model: ref, Steps: steps},
		"plan":       {Model: ref, Steps: steps},
		"general":    {Model: ref, Steps: steps},
		"explore":    {Model: ref, Steps: steps},
		"title":      {Model: ref, Disabled: true},
		"summary":    {Model: ref},
		"compaction": {Model: ref},
	}
	for _, name := range openCodeSubagentAgents {
		a := agents[name]
		a.Permissions = []openCodeRuleJSON{openCodeSubagentDeny}
		agents[name] = a
	}
	permissions, err := openCodePermissionRules(openCodePermissionMap(in.Run, in.BinDir, in.StageBinDir))
	if err != nil {
		return OpenCodeRunConfig{}, fmt.Errorf("opencode config: permissions: %w", err)
	}
	bounds := openCodeToolOutputBounds(in.ToolOutput, in.Run.Stage, onEndpoint)
	built.ReadMaxLines = bounds.ReadMaxLines
	built.ExplorationBudget = openCodeExplorationBudget(in.ToolOutput, in.Run.Stage,
		onEndpoint || models.IsLocalModel("opencode", model, nil))
	cfg := openCodeConfigJSON{
		Model:        ref,
		DefaultAgent: openCodeDefaultAgent,
		Policies:     openCodeProviderPolicies(key),
		Providers:    providers,
		Agents:       agents,
		Compaction:   openCodeCompaction(known),
		ToolOutput:   openCodeToolOutputJSON{MaxLines: bounds.MaxLines, MaxBytes: bounds.MaxBytes},
		Share:        openCodeShareDisabled,
		Update:       openCodeUpdateDisable,
		Snapshots:    in.Snapshot,
		LSP:          in.LSP,
		Formatter:    in.Formatter,
		MCP:          openCodeMcp(mcp),
		Instructions: instructions,
		Skills:       []string{},
		Permissions:  permissions,
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		return OpenCodeRunConfig{}, fmt.Errorf("opencode config: %w", err)
	}
	if names := openCodeUnpastableRefs(string(raw), in.Lookup); len(names) > 0 {
		return OpenCodeRunConfig{}, fmt.Errorf(
			"opencode config: refused, because the value of %s holds a quote, a backslash, a control character or {file:, and OpenCode pastes a variable's value into its config text unescaped: the config would not parse, and OpenCode's error would print it with every credential it resolved in it, the MCP servers' included. "+
				"Correct the value; one read from a file with CRLF line endings ends in a carriage return",
			strings.Join(names, ", "))
	}
	if err := validateOpenCodeConfigDocument(string(raw)); err != nil {
		return OpenCodeRunConfig{}, err
	}
	if err := checkOpenCodeConfigContentSize(string(raw)); err != nil {
		return OpenCodeRunConfig{}, err
	}
	built.Content = string(raw)
	return built, nil
}

// openCodeShareDisabled and openCodeUpdateDisable are the values of share and
// update every document carries: no session is shared, and OpenCode never
// updates itself mid-run.
const (
	openCodeShareDisabled = "disabled"
	openCodeUpdateDisable = "disable"
)

// openCodeSubagentDeny is the rule every agent in openCodeSubagentAgents
// carries.
var openCodeSubagentDeny = openCodeRuleJSON{Action: openCodeSubagentAction, Resource: openCodeAnyResource, Effect: openCodeDeny}

// openCodeSubagentAction is 2.x's action for starting a subagent (1.x's
// task), openCodeAnyResource the resource every rule for a whole action
// names, and openCodeDefaultAgent the agent a stage runs on.
const (
	openCodeSubagentAction = "subagent"
	openCodeAnyResource    = "*"
	openCodeDefaultAgent   = "build"
)

// openCodeProviderPolicies denies provider.use for every provider, then
// allows the dispatched key alone (1.x's enabled_providers: [key]).
func openCodeProviderPolicies(key string) []openCodeRuleJSON {
	return []openCodeRuleJSON{
		{Action: openCodeProviderUse, Resource: openCodeAnyResource, Effect: openCodeDeny},
		{Action: openCodeProviderUse, Resource: key, Effect: openCodeAllow},
	}
}

// openCodeProviderUse is the policy action that gates loading a provider.
const openCodeProviderUse = "provider.use"

// openCodeEndpointProvider is a declared endpoint's complete provider block.
func openCodeEndpointProvider(ep OpenCodeEndpoint, urlFile string, entries map[string]openCodeModelJSON) openCodeProviderJSON {
	env := []string{}
	return openCodeProviderJSON{
		Package: openCodePackagePrefix + openCodeEndpointNPM,
		Env:     &env,
		Settings: openCodeProviderSettingsJSON{
			BaseURL:       "{file:" + urlFile + "}",
			APIKey:        openCodeAPIKeyRef(ep.APIKeyEnv),
			HeaderTimeout: ep.HeaderTimeout.Milliseconds(),
			ChunkTimeout:  ep.ChunkTimeout.Milliseconds(),
		},
		Models: entries,
	}
}

// openCodeEndpointModel is a declared endpoint model's entry: the modelID and
// package pins, its limits, tool calls, and its declared variants.
func openCodeEndpointModel(modelID string, limit config.OpenCodeLimit, variants []string) openCodeModelJSON {
	return openCodeModelJSON{
		ModelID:      modelID,
		Package:      openCodePackagePrefix + openCodeEndpointNPM,
		Limit:        &openCodeLimitJSON{Context: limit.Context, Input: limit.Context, Output: limit.Output},
		Capabilities: &openCodeCapabilitiesJSON{Tools: true},
		Variants:     openCodeVariants(variants),
	}
}

// openCodeEnvSubstitutionRE is the reference OpenCode 1.18.30 replaces with a
// variable's value in its config text before it parses it (read from its
// bundled source: /\{env:([^}]+)\}/g).
var openCodeEnvSubstitutionRE = regexp.MustCompile(`\{env:([^}]+)\}`)

// openCodeUnpastableRefs names, sorted, each variable a {env:NAME} in content
// refers to whose value, as lookup reads the environment OpenCode inherits,
// OpenCode cannot paste into the text (codexprovision.OpenCodeUnpastable).
// One such value fails the parse of the whole config, and OpenCode's error
// prints the text it substituted, with every value it resolved, so the
// content is checked as a whole: ANTHROPIC_API_KEY as well as every MCP
// server's variables, which ProvisionOpenCode has already checked server by
// server.
func openCodeUnpastableRefs(content string, lookup func(string) (string, bool)) []string {
	var names []string
	for _, m := range openCodeEnvSubstitutionRE.FindAllStringSubmatch(content, -1) {
		if value, ok := lookup(m[1]); ok && codexprovision.OpenCodeUnpastable(value) {
			names = append(names, m[1])
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// openCodeAnthropicModelRefusal refuses an anthropic model whose entry the
// per-run config cannot pin (ADR-022 § 17). Observed on 1.18.30, and not
// re-checked on 2.2.7, a model entry in any config layer defines the model, and one the bundled catalog does not list
// then has no limits, so OpenCode never compacts its session. A fast-mode
// entry is one OpenCode derives from a base model and sends under the base
// model's id with options and a header of its own: pinning the entry's own id
// sends a model Anthropic does not serve, and pinning the base model's id
// drops the options and the header, so it is refused for its base model. This
// is a naming refusal, not a control: it only blocks dispatching a model id
// that names a fast-mode entry. A repository config can still set
// options.speed or options.fallbacks on the dispatched base model's own
// entry and turn the same beta headers on without naming the fast-mode entry
// at all; #1638 is what closes that route.
func openCodeAnthropicModelRefusal(model, modelID string) error {
	served, listed := openCodeAnthropicModels[modelID]
	switch {
	case !listed:
		var dispatchable []string
		for id, s := range openCodeAnthropicModels {
			if s == id {
				dispatchable = append(dispatchable, id)
			}
		}
		slices.Sort(dispatchable)
		return fmt.Errorf(
			"model %q is refused: the anthropic models of OpenCode's bundled catalog (opencode "+openCodeCatalogVersion+") do not include %q, so OpenCode knows no limits for it, and it never compacts a session whose context limit is 0. "+
				"Dispatch a model the catalog lists: anthropic/ followed by %s",
			model, modelID, strings.Join(dispatchable, ", "))
	case served != modelID:
		return fmt.Errorf(
			"model %q is refused: it is the fast-mode entry OpenCode derives from anthropic/%s, which it sends under that model's id with options and a header of its own, and the per-run config cannot pin the model OpenCode sends for it without dropping them. "+
				"Dispatch anthropic/%s instead",
			model, served, served)
	}
	return nil
}

// openCodeCompaction is the compaction policy for a model whose limits are
// known, or OpenCode's own bounds when they are not (a hosted model, whose
// limits come from OpenCode's catalog). For a known model, reserved is the
// output limit, so with the block's limit.input at limit.context the
// threshold is limit.context less limit.output. buffer is 1.x's reserved and
// keep.tokens its preserve_recent_tokens.
func openCodeCompaction(known *config.OpenCodeLimit) openCodeCompactionJSON {
	c := openCodeCompactionJSON{
		Auto:   true,
		Keep:   openCodeCompactionKeepJSON{Tokens: openCodeCompactionPreserveCap},
		Buffer: openCodeCompactionReservedCap,
	}
	if known != nil {
		c.Buffer = known.Output
		usable := known.Context - known.Output
		c.Keep.Tokens = min(openCodeCompactionPreserveCap, max(openCodeCompactionPreserveFloor, usable/4))
	}
	return c
}

// openCodeOutputTokenMax is the most opencode 1.18.30 asks a model for in one
// reply, and what it asks for when the model's limit.output is 0 (its
// OUTPUT_TOKEN_MAX).
const openCodeOutputTokenMax = 32000

// resolveLimit is the limits a dispatch of modelID, the id after the
// endpoint's key, gets on ep, with the warnings to print (ADR-022 § 7, § 13).
// desc is the model's descriptor as discovered from the server, and
// discoverErr the reason it is unresolved. Each limit is:
//
//   - the machine-tier override in ep.Limit when it sets one, except that a
//     context above the window the server has loaded the model with is
//     clamped to that window, with a warning, because the server fails a
//     request past it;
//   - otherwise the descriptor's: its context window, and its output cap or,
//     since LM Studio reports none, the smaller of OpenCode's own reply cap
//     and a quarter of the window;
//   - otherwise the dispatch is refused with the reason discovery gave.
//
// A limit is never 0: OpenCode never compacts a session whose context limit
// is 0 (opencode 1.18.30's overflow check returns false for it), and a
// session then runs into the server's loaded window. limit.output is then
// lowered to maxTokens when one is set.
func (ep OpenCodeEndpoint) resolveLimit(modelID string, maxTokens int, desc models.LocalDescriptor, discoverErr error) (config.OpenCodeLimit, []string, error) {
	key := ep.ConfigKey
	for _, v := range []struct {
		name  string
		value int
	}{{"context", ep.Limit.Context}, {"output", ep.Limit.Output}} {
		if v.value < 0 {
			return config.OpenCodeLimit{}, nil, fmt.Errorf("%s.limit.%s is negative (%d) for endpoint %s: set it to a number of tokens, or remove it to use the value discovered from the server", key, v.name, v.value, ep.ID)
		}
	}
	if discoverErr == nil && desc.ContextWindow <= 0 {
		discoverErr = errors.New("the server reported no context window")
	}
	discovered := discoverErr == nil
	unresolved := func(name, what string) error {
		return fmt.Errorf(
			"%s.limit.%s is not set for endpoint %s, and %s could not be discovered from the server (%v). OpenCode compacts a session only when it knows the model's limits, and with a context limit of 0 it never does, so the stage would run into the server's loaded window. "+
				"Make the server report it, or set %s.limit.context to the context the server has loaded (at or below it, not the model's maximum) and %s.limit.output to the most one reply may use, in %s",
			key, name, ep.ID, what, discoverErr, key, key, config.MachineConfigFile())
	}

	var warnings []string
	limit := ep.Limit
	switch {
	case limit.Context > 0 && discovered && limit.Context > desc.ContextWindow:
		warnings = append(warnings, fmt.Sprintf(
			"%s.limit.context (%d) is larger than the %d tokens endpoint %s has loaded %s with, and the server fails a request past its loaded window: this dispatch uses %d. Set %s.limit.context at or below %d, or load the model with a larger context",
			key, limit.Context, desc.ContextWindow, ep.ID, modelID, desc.ContextWindow, key, desc.ContextWindow))
		limit.Context = desc.ContextWindow
	case limit.Context > 0:
	case discovered:
		limit.Context = desc.ContextWindow
	default:
		return config.OpenCodeLimit{}, nil, unresolved("context", "the window it has loaded "+modelID+" with")
	}
	switch {
	case limit.Output > 0:
	case discovered && desc.MaxOutput > 0:
		limit.Output = desc.MaxOutput
	case discovered:
		limit.Output = min(openCodeOutputTokenMax, limit.Context/4)
	default:
		return config.OpenCodeLimit{}, nil, unresolved("output", "the most one reply from "+modelID+" may use")
	}
	if limit.Output <= 0 || limit.Output >= limit.Context {
		return config.OpenCodeLimit{}, nil, fmt.Errorf("%s.limit.output (%d) must be more than 0 and less than %s.limit.context (%d) for endpoint %s: a reply cannot take the whole window", key, limit.Output, key, limit.Context, ep.ID)
	}
	if maxTokens > 0 && maxTokens < limit.Output {
		limit.Output = maxTokens
	}
	return limit, warnings, nil
}

// dispatchLimit is the limits a dispatch of model ("<key>/<modelID>") gets on
// ep: resolveLimit over what discover finds on the server, or over nothing
// when discover is nil.
func (ep OpenCodeEndpoint) dispatchLimit(model, modelID string, maxTokens int, discover func(OpenCodeEndpoint, string) (models.LocalDescriptor, error)) (config.OpenCodeLimit, []string, error) {
	desc, discoverErr := models.LocalDescriptor{}, errors.New("nothing discovers it")
	if discover != nil {
		desc, discoverErr = discover(ep, model)
	}
	return ep.resolveLimit(modelID, maxTokens, desc, discoverErr)
}

// OpenCodeContextWindow is the context limit a dispatch of model, the -m
// value "<key>/<model-id>", gets on this machine: the same limit
// BuildOpenCodeConfig writes into the run's config for a declared endpoint
// (the machine-tier limit.context, clamped to the loaded window, else the
// window discovered from the server). It is 0 with a nil error when model
// names no declared endpoint (a hosted provider, whose window the model
// registry describes), and 0 with the reason when the endpoint's limit does
// not resolve.
func OpenCodeContextWindow(ctx context.Context, settings config.OpenCodeConfig, model string) (int, error) {
	m, err := OpenCodeModelArg(model)
	if err != nil {
		return 0, err
	}
	key, modelID, _ := strings.Cut(m, "/")
	endpoints, err := OpenCodeEndpoints(settings)
	if err != nil {
		return 0, err
	}
	ep, declared := findOpenCodeEndpoint(endpoints, key)
	if !declared {
		return 0, nil
	}
	discover := func(ep OpenCodeEndpoint, model string) (models.LocalDescriptor, error) {
		return openCodeLocalDiscoveryContext(ctx, ep, model)
	}
	limit, _, err := ep.dispatchLimit(m, modelID, 0, discover)
	if err != nil {
		return 0, err
	}
	return limit.Context, nil
}

func findOpenCodeEndpoint(endpoints []OpenCodeEndpoint, key string) (OpenCodeEndpoint, bool) {
	for _, ep := range endpoints {
		if ep.ID == key {
			return ep, true
		}
	}
	return OpenCodeEndpoint{}, false
}

// openCodeAPIKeyRef is options.apiKey for an endpoint's credential: a
// reference to the environment variable its api_key_env names, or "" when it
// has none. It is never a literal (ADR-022 § Endpoints: "Credentials are
// supplied only via api_key_env").
func openCodeAPIKeyRef(apiKeyEnv string) string {
	if apiKeyEnv == "" {
		return ""
	}
	return "{env:" + apiKeyEnv + "}"
}

// openCodeDeclaredVariants is the Variants an endpoint's own declared Models
// list carries for modelID, or nil when the endpoint declares no entry for
// it (the legacy flat-key endpoint never does).
func openCodeDeclaredVariants(models []config.OpenCodeEndpointModel, modelID string) []string {
	for _, m := range models {
		if m.ID == modelID {
			return m.Variants
		}
	}
	return nil
}

// openCodeReservedRequestKeys are request-body fields request_options may
// not set: the ones that choose what is sent and where the answer goes.
var openCodeReservedRequestKeys = map[string]bool{
	"model": true, "messages": true, "tools": true, "tool_choice": true,
	"stream": true, "stream_options": true, "baseURL": true, "apiKey": true,
}

// openCodeRequestOptions resolves the dispatched model's request options for
// one stage: the model's request_options, then the stage's own entry key by
// key. Reserved keys are dropped, so request_options can tune a request but
// never redirect one. nil when the operator set none.
func openCodeRequestOptions(models []config.OpenCodeEndpointModel, modelID, stage string) map[string]any {
	for _, m := range models {
		if m.ID != modelID {
			continue
		}
		out := map[string]any{}
		for k, v := range m.RequestOptions {
			out[k] = v
		}
		for k, v := range m.StageRequestOptions[stage] {
			out[k] = v
		}
		for k := range out {
			if openCodeReservedRequestKeys[k] {
				delete(out, k)
			}
		}
		if len(out) == 0 {
			return nil
		}
		return out
	}
	return nil
}

// openCodeIsLocalKey reports whether model's provider key names a model
// server the operator runs (lmstudio, ollama), which only a declared endpoint
// can describe. A key outside the normalization table, such as a second
// endpoint's id, is not one; BuildOpenCodeConfig refuses it unless an
// endpoint declares it, because it is not a catalog key either.
func openCodeIsLocalKey(model string) bool {
	provider, _, _ := models.ParseOpenCodeModel(model)
	return models.IsLocalProvider(provider)
}

// openCodeEndpointURLFile is where the run keeps endpoint id's base URL.
func openCodeEndpointURLFile(root, id string) string {
	return filepath.Join(root, openCodeRunFilesDir, id+".base-url")
}

// openCodeSteeringFile is where the run keeps the baseline steering its
// config's instructions name.
func openCodeSteeringFile(root string) string {
	return filepath.Join(root, openCodeRunFilesDir, "steering.md")
}

// openCodeInstructionEntries is the config's instructions list, and the file
// the baseline steering is written to: the repository's steering files first,
// each an absolute path inside the worktree, then that file, in the run root.
// Every entry passes codexprovision.OpenCodeInstructionPathError, so none is
// a URL, which OpenCode would fetch, a name OpenCode would read as a file
// pattern, or a {env:...} or {file:...} reference (ADR-022 § 10).
// ProvisionOpenCode gives no other kind; one is refused all the same, because
// this is the one writer of a run's config.
func openCodeInstructionEntries(repo codexprovision.OpenCodeProvision, runRoot string) ([]string, map[string]string, error) {
	entries := []string{}
	if len(repo.Instructions) > 0 && (!filepath.IsAbs(repo.Root) || filepath.Clean(repo.Root) != repo.Root) {
		return nil, nil, fmt.Errorf("opencode config: the worktree %q the steering files are in is not an absolute, clean path", repo.Root)
	}
	for _, path := range repo.Instructions {
		if err := codexprovision.OpenCodeInstructionPathError(path); err != nil {
			return nil, nil, fmt.Errorf("opencode config: instructions entry refused: %w", err)
		}
		if !strings.HasPrefix(path, repo.Root+string(filepath.Separator)) {
			return nil, nil, fmt.Errorf("opencode config: instructions entry %q is outside the worktree %s", path, repo.Root)
		}
		entries = append(entries, path)
	}
	if repo.Steering == "" {
		return entries, nil, nil
	}
	file := openCodeSteeringFile(runRoot)
	if err := codexprovision.OpenCodeInstructionPathError(file); err != nil {
		return nil, nil, fmt.Errorf("opencode config: the steering file: %w", err)
	}
	return append(entries, file), map[string]string{file: repo.Steering}, nil
}

// openCodeEnvRefRE is the one form of OpenCode substitution an MCP server may
// carry: a {env:VAR} reference, which codexprovision translates each ${VAR}
// of the pipeline's MCP config to.
var openCodeEnvRefRE = regexp.MustCompile(`\{env:[A-Za-z_][A-Za-z0-9_]*\}`)

// openCodeCheckMcpServers returns the config's mcp block. A server must be a
// local one with a command or a remote one with a URL, and no name or value
// may hold OpenCode's substitution syntax other than a {env:VAR} reference:
// a {file:...} reference would read a file into the config, and a malformed
// {env: reference could read a variable no ${VAR} named.
func openCodeCheckMcpServers(servers map[string]codexprovision.OpenCodeMcpServer) (map[string]codexprovision.OpenCodeMcpServer, error) {
	out := map[string]codexprovision.OpenCodeMcpServer{}
	for name, s := range servers {
		switch {
		case s.Type == "local" && len(s.Command) > 0 && s.URL == "":
		case s.Type == "remote" && s.URL != "" && len(s.Command) == 0:
		default:
			return nil, fmt.Errorf("opencode config: MCP server %q is neither a local server with a command nor a remote one with a url", name)
		}
		values := []string{name, s.Cwd, s.URL}
		values = append(values, s.Command...)
		for k, v := range s.Environment {
			values = append(values, k, v)
		}
		for k, v := range s.Headers {
			values = append(values, k, v)
		}
		for _, v := range values {
			if rest := openCodeEnvRefRE.ReplaceAllString(v, ""); strings.Contains(rest, "{env:") || strings.Contains(rest, "{file:") {
				return nil, fmt.Errorf("opencode config: MCP server %q holds OpenCode substitution syntax other than a {env:VAR} reference", name)
			}
		}
		out[name] = s
	}
	return out, nil
}

// openCodeCheckRunRoot refuses a root the content cannot refer into: it must
// be absolute, and a {file:...} reference ends at the first '}' and is read
// from the JSON text as written, so the path may hold no brace, quote,
// backslash or control character.
func openCodeCheckRunRoot(root string) error {
	if !filepath.IsAbs(root) {
		return fmt.Errorf("opencode config: the run root %q is not an absolute path", root)
	}
	if strings.ContainsAny(root, "{}\"\\") || strings.IndexFunc(root, unicode.IsControl) >= 0 {
		return fmt.Errorf("opencode config: the run root %q holds a brace, quote, backslash or control character, which a config file reference cannot carry", root)
	}
	return nil
}

// OpenCodeRunRequest is what PrepareOpenCodeRun prepares a spawn from.
type OpenCodeRunRequest struct {
	// Home is the operator's home directory, which the run's home/ forwards
	// to (linkOperatorHome).
	Home string
	// StateHome is the machine-state root (layout.StateHome, ADR-024 § 2) the
	// per-run root lives under, at STATE/opencode/runs/<ID>.
	StateHome string
	// ID names the run root: a run identity, or one minted for the dispatch.
	ID string
	// MachineConfigDir is the machine-tier config directory
	// (config.MachineConfigDir).
	MachineConfigDir string
	// Run is the dispatch.
	Run RunOptions
	// Settings is the machine-tier `opencode:` block
	// (config.LoadOpenCodeConfig).
	Settings config.OpenCodeConfig
	// Lookup reads the environment this process inherited.
	Lookup func(string) (string, bool)
	// GOOS is runtime.GOOS.
	GOOS string
	// ManagedConfigFiles replaces the machine's managed OpenCode config files
	// (openCodeManagedConfigFiles); nil means this machine's. Only tests set
	// it, because the real files are outside any directory a test may write.
	ManagedConfigFiles []string
	// McpForge is the forge the MCP servers are read from, for the
	// repository Run records (RunOptions.TargetRepo, else RunOptions.Repo):
	// OpenCodeMcpForge on the adapter's path and the verb's. nil starts no
	// server.
	McpForge forge.DefaultBranchFileService
	// BinDir is the running nightgauge binary's directory (NIGHTGAUGE_BIN's
	// dir), part of the permission map's external_directory allow-list
	// (openCodePermissionMap, #1638). The adapter's PrepareRunRoot and the
	// `nightgauge opencode config` verb (cmd/nightgauge/opencode.go) both set
	// it to OpenCodeBinDir(), so TestOpenCodeConfigVerbMatchesTheAdapter's
	// byte-for-byte comparison holds; "" (a caller, typically a test, that
	// does not set it) adds no NIGHTGAUGE_BIN entry to the allow-list.
	BinDir string
	// KnowledgeDir is the absolute knowledge-base directory (#2193), handed
	// to the plugin in opencodeplugin.EnvKnowledgeDir so the exploration
	// budget exempts its reads, and allow-listed for read and write in the
	// permission map (#2194). Run.KnowledgeDir, when set, takes precedence.
	// "" sets nothing.
	KnowledgeDir string
}

// OpenCodeRun is everything an opencode spawn is given besides its argv and
// the adapter's own exports, and the JSON `nightgauge opencode config` prints.
type OpenCodeRun struct {
	// SchemaVersion is OpenCodeConfigSchemaVersion.
	SchemaVersion string `json:"schema_version"`
	// ConfigContent is OPENCODE_CONFIG_CONTENT.
	ConfigContent string `json:"config_content"`
	// Env is every variable the spawn sets from the run: the isolation
	// variables (OpenCodeIsolationEnv) and OPENCODE_CONFIG_CONTENT. It holds
	// no credential.
	Env map[string]string `json:"env"`
	// EnvWithhold is what the spawn must not inherit: a caller removes every
	// inherited variable it names before it adds Env, as the manager does for
	// the Go path (OpenCodeAdapter.WithholdsEnv).
	EnvWithhold OpenCodeEnvWithhold `json:"env_withhold"`
	// PluginDir is where InstallNightgaugePlugin writes the plugin tree,
	// inside the run's OpenCode config directory but deliberately NOT named
	// "plugin" or "plugins": 1.18.30 auto-loads every file directly under
	// either of those two names in an OpenCode config directory, in addition
	// to loading whatever the config's own `plugin` array names (#1635 fix
	// round finding 2) — so a PluginDir named "plugin" and a `plugin` array
	// entry pointing into it load the SAME file twice, and every hook in it
	// (careful-gate included) fires twice per tool call. The config's
	// `plugin` array entry (addNightgaugePluginToConfig) is the one and only
	// thing that makes OpenCode load it.
	PluginDir string `json:"plugin_dir"`
	// RunDir is the run's root.
	RunDir string `json:"run_dir"`
	// Binary is the absolute path of the opencode binary the adapter's
	// version policy vetted for this dispatch (ResolveOpenCodeBinary: the
	// opencode.binary pin, else the opencode on PATH). Only
	// `nightgauge opencode config` sets it, so an SDK caller (#1648) spawns
	// the binary the verb checked rather than whatever opencode its own PATH
	// finds. The Go spawn path takes the pin from PrepareRunRoot instead.
	Binary string `json:"binary,omitempty"`
	// RunID is the run identity RunDir is named by: the verb's --run-id, or
	// the one it minted. Only `nightgauge opencode config` sets it, so an SDK
	// caller can delete the root with `nightgauge opencode cleanup` at the
	// run's end, as the Go scheduler does (ADR-022 § 22).
	RunID string `json:"run_id,omitempty"`
	// PluginVersion is the plugin_version the Nightgauge plugin's handshake
	// sentinel must carry (opencodeplugin.PluginVersion), set by
	// InstallNightgaugePlugin, so a caller outside this binary verifies the
	// handshake against the version the verb installed, not a copy of it.
	PluginVersion string `json:"plugin_version,omitempty"`
	// Home is the OS home directory (OpenCodeRunRequest.Home) the run was
	// built for. InstallNightgaugePlugin uses it, not exported in Env, to
	// find the operator's $HOME/.opencode (#1635 fix round finding 3):
	// isolation moves the run's own OpenCode config directory but not that
	// one, so a plugin-bearing config still leaves it needing a seed of its
	// own.
	Home string `json:"-"`
	// OperatorInstallRisk is the operator-owned OpenCode config directory
	// InstallNightgaugePlugin found at risk of OpenCode's own plugin install
	// waiting on the registry (operatorInstallRisk), or "". It is handed to
	// the manager's watchdog through RunRoot.OperatorInstallRisk, never
	// through Env, so neither the child nor `nightgauge opencode config`
	// sees it (#1802).
	OperatorInstallRisk string `json:"-"`
	// NonLoopback is false only when the stage dispatches to a declared
	// endpoint on this machine. It is true for an endpoint elsewhere and for
	// every hosted provider, so a claim that the run stays offline does not
	// hold.
	NonLoopback bool `json:"non_loopback"`
	// Endpoints are the ids of the endpoints the run's config declares
	// (OpenCodeEndpoints), for the stage record's endpoint (ADR-022 § 2).
	Endpoints []string `json:"-"`
}

// OpenCodeInheritedConfigFiles is what OpenCode 1.18.30 loads from a config
// directory, OPENCODE_CONFIG_DIR and $HOME/.opencode included: the file set a
// dispatch with opencode.inherit_user_config on reads from the operator's
// OpenCode config. Messages that describe that opt-in name this set rather
// than the whole directory (ADR-022 § 8).
const OpenCodeInheritedConfigFiles = "opencode.json, opencode.jsonc and the agent, command, mode, plugin, tool and skill directories"

// OpenCodeInheritedConfigNotLoaded is what a config directory can hold that
// OpenCode does not load from it, so an inherited run does not read it either.
const OpenCodeInheritedConfigNotLoaded = "not config.json, the legacy TOML config file or the global AGENTS.md"

// OpenCodeEnvWithhold is OpenCodeAdapter.WithholdsEnv for one dispatch, as
// data: an inherited variable is withheld when it is one of Names, or when
// its name starts with one of Prefixes and it is not one of Keep (#1657).
// Names and Keep are sorted.
type OpenCodeEnvWithhold struct {
	Prefixes []string `json:"prefixes"`
	Names    []string `json:"names"`
	// Keep are the names under a prefix that are not withheld: the NIGHTGAUGE_*
	// variables the child needs (OpenCodeNightgaugeEnvAllow) and those the
	// operator part of the run's config references as {env:NAME}, outside
	// its repository "mcp" block (OpenCodeWithholdsNightgaugeEnv, #4261).
	Keep []string `json:"keep"`
}

// Withholds reports whether the set withholds an inherited variable named name.
func (w OpenCodeEnvWithhold) Withholds(name string) bool {
	if slices.Contains(w.Names, name) {
		return true
	}
	for _, p := range w.Prefixes {
		if strings.HasPrefix(name, p) {
			return !slices.Contains(w.Keep, name)
		}
	}
	return false
}

// openCodeConfigEnvRef matches a {env:NAME} reference in a per-run config.
var openCodeConfigEnvRef = regexp.MustCompile(`\{env:([^}]*)\}`)

// openCodeConfigMcpKey is the per-run config's top-level key holding the
// repository's MCP servers (openCodeMcpJSON's `json:"mcp"`).
const openCodeConfigMcpKey = "mcp"

// openCodeOperatorEnvRefs returns, sorted and unique, every NAME a per-run
// config references as {env:NAME} outside its top-level "mcp" block (#4261).
// The MCP servers come from the repository's default branch, so a reference
// there is repository content and must not keep a withheld variable; the rest
// of the config is the operator's. Content that is not a JSON object yields
// nothing, so a config the check cannot read keeps nothing (fail closed).
func openCodeOperatorEnvRefs(configContent string) []string {
	var top map[string]json.RawMessage
	if err := json.Unmarshal([]byte(configContent), &top); err != nil || top == nil {
		return nil
	}
	delete(top, openCodeConfigMcpKey)
	var refs []string
	for _, raw := range top {
		for _, m := range openCodeConfigEnvRef.FindAllStringSubmatch(string(raw), -1) {
			refs = append(refs, m[1])
		}
	}
	slices.Sort(refs)
	return slices.Compact(refs)
}

// OpenCodeStageCredentialWithhold is the shared credential rule's half of an
// opencode stage's withhold, for a caller that composes the child's
// environment outside the manager (the opencode config verb, which the SDK
// applies as env_withhold): the sorted names in environ that the rule withholds
// from the opencode adapter, with the {env:NAME} references of the config's
// operator part declared (openCodeOperatorEnvRefs).
// extra is the operator's StageEnvAllowVar list.
func OpenCodeStageCredentialWithhold(environ []string, configContent string, extra []string) []string {
	declared := openCodeOperatorEnvRefs(configContent)
	name := (&OpenCodeAdapter{}).Name()
	var out []string
	for _, kv := range environ {
		key, _, _ := strings.Cut(kv, "=")
		if key != "" && StageWithholdsCredentialEnv(name, key, declared, extra) {
			out = append(out, key)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// OpenCodeEnvWithholdFor is the withheld set of a dispatch to model whose
// per-run config is configContent. It withholds exactly what
// OpenCodeAdapter.WithholdsEnv does: every OPENCODE_* variable, the provider
// base-URL variables, every catalog variable of a model service other than
// the dispatched one, and every NIGHTGAUGE_* variable but the ones the child
// needs or the operator's part of its config references (not its repository
// MCP servers, #4261).
func OpenCodeEnvWithholdFor(model, configContent string) OpenCodeEnvWithhold {
	names := slices.Clone(openCodeEndpointEnv)
	for name := range openCodeCatalogEnvNames {
		if OpenCodeWithholdsEnv(model, name) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	keep := slices.Clone(OpenCodeNightgaugeEnvAllow)
	for _, name := range openCodeOperatorEnvRefs(configContent) {
		if strings.HasPrefix(name, openCodeNightgaugePrefix) && !slices.Contains(OpenCodeNightgaugeEnvAllow, name) {
			keep = append(keep, name)
		}
	}
	slices.Sort(keep)
	return OpenCodeEnvWithhold{
		Prefixes: []string{openCodeWithheldPrefix, openCodeNightgaugePrefix},
		Names:    slices.Compact(names),
		Keep:     slices.Compact(keep),
	}
}

// PrepareOpenCodeRun builds the config for req.Run, and only when that
// succeeds, and the machine holds no OpenCode config a run cannot be isolated
// from, creates the run's root, or reuses it, writes the files the config
// refers to and resolves the isolation environment. A refused dispatch
// creates nothing. Creating a root also sweeps the roots no stage has used
// for OpenCodeOrphanMaxAge, and a root holding stored logins is refused
// (openCodeStoredLoginRefusal).
//
// The config carries what the stage is given from the repository in
// req.Run.WorktreeDir (codexprovision.ProvisionOpenCode): its steering as
// instructions, and the MCP servers of the default branch of the repository
// req.Run records, as req.McpForge serves them, less any server a variable of
// which holds a value OpenCode cannot paste into its config text; a dispatch
// whose ANTHROPIC_API_KEY holds one is refused (BuildOpenCodeConfig). Each
// value is read in the environment OpenCode is spawned with
// (openCodeSpawnLookup): the run's isolation variables laid over req.Lookup,
// less what the spawn withholds. A dispatch without a worktree is refused,
// because it would run with neither. A prepared run says on stderr what it is
// given and what it is not.
//
// Unless req.Settings opts into the operator's own OpenCode config, the
// dispatch gets its own per-run HOME (OpenCodeIsolationEnv), which keeps
// OpenCode from ever finding a $HOME/.opencode to read or install into; the
// machine's managed OpenCode config still refuses the dispatch
// (openCodeManagedConfigRefusal), because nothing moves it. With the opt-in,
// stderr says what the run reads instead.
//
// The adapter's PrepareRunRoot and `nightgauge opencode config` both call it,
// so the SDK path and the Go path run under the same bytes and the same
// refusals.
func PrepareOpenCodeRun(req OpenCodeRunRequest) (*OpenCodeRun, error) {
	rootPath, err := OpenCodeRunRoot(req.StateHome, req.ID)
	if err != nil {
		return nil, err
	}
	if req.Lookup == nil {
		return nil, errors.New("opencode: no inherited environment to prepare the run against")
	}
	// One knowledge base per run (#2194): the dispatch's own (the manager's
	// runKnowledgeDir) wins; a caller that names only a workspace root gets
	// that root's. The permission map's external_directory allow-list and
	// the plugin's env both read it from here, so they cannot disagree.
	if req.Run.KnowledgeDir == "" {
		req.Run.KnowledgeDir = req.KnowledgeDir
	}
	req.KnowledgeDir = req.Run.KnowledgeDir
	// OpenCode resolves each {env:NAME} of its config in the environment it is
	// spawned with, so every value is checked there: the isolation variables
	// the run sets over what this process inherited, less what the spawn
	// withholds. They depend on the root's path alone, and nothing is created
	// yet.
	isolation, err := OpenCodeIsolationEnv(openCodeIsolationFor(req, rootPath))
	if err != nil {
		return nil, err
	}
	spawnLookup := openCodeSpawnLookup(req.Lookup, isolation, req.Run.Model)
	input, err := OpenCodeConfigInputFor(req.Settings, req.Run, rootPath, spawnLookup)
	if err != nil {
		return nil, err
	}
	input.BinDir = req.BinDir
	mcp := codexprovision.McpSource{Repo: openCodeRunRepo(req.Run), Forge: req.McpForge}
	if input.Repository, err = codexprovision.ProvisionOpenCode(context.Background(), req.Run.WorktreeDir, mcp, spawnLookup); err != nil {
		return nil, fmt.Errorf("opencode: %w", err)
	}
	built, err := BuildOpenCodeConfig(input)
	if err != nil {
		return nil, err
	}
	if req.Settings.InheritUserConfig {
		fmt.Fprintf(os.Stderr, "[opencode] %s is on: this dispatch also reads your own OpenCode config: %s, from %s and from ~/.opencode, and any managed OpenCode config on this machine (%s). Every key the per-run config sets still wins over it except a managed config's, which outranks them all; stored logins are not inherited, but an API key written in that config is\n",
			openCodeInheritSetting, OpenCodeInheritedConfigFiles, isolation["OPENCODE_CONFIG_DIR"], OpenCodeInheritedConfigNotLoaded)
	} else {
		managed := req.ManagedConfigFiles
		if managed == nil {
			managed = openCodeManagedConfigFiles(req.GOOS, openCodeUsername())
		}
		if err := openCodeManagedConfigRefusal(managed); err != nil {
			return nil, err
		}
	}

	for _, warning := range built.Warnings {
		fmt.Fprintf(os.Stderr, "[opencode] %s\n", warning)
	}
	root, created, err := EnsureOpenCodeRunRoot(req.StateHome, req.Home, req.ID, req.Lookup)
	if err != nil {
		return nil, err
	}
	if created {
		removed, sweepErr := SweepOpenCodeRunRoots(req.StateHome, OpenCodeOrphanMaxAge, time.Now())
		if len(removed) > 0 {
			fmt.Fprintf(os.Stderr, "[opencode] deleted %d per-run root(s) no stage had used for %s: %s\n",
				len(removed), OpenCodeOrphanMaxAge, strings.Join(removed, ", "))
		}
		if sweepErr != nil {
			fmt.Fprintf(os.Stderr, "[opencode] orphaned per-run root sweep (non-fatal): %v\n", sweepErr)
		}
	}
	if err := openCodeStoredLoginRefusal(root); err != nil {
		return nil, err
	}
	if err := writeOpenCodeRunFiles(root, built.Files); err != nil {
		return nil, err
	}
	env, err := OpenCodeIsolationEnv(openCodeIsolationFor(req, root))
	if err != nil {
		return nil, err
	}
	env[openCodeConfigContentEnvVar] = built.Content
	env[opencodeplugin.EnvReadMaxLines] = strconv.Itoa(built.ReadMaxLines)
	env[opencodeplugin.EnvExplorationBudget] = strconv.Itoa(built.ExplorationBudget)
	if req.KnowledgeDir != "" {
		env[opencodeplugin.EnvKnowledgeDir] = req.KnowledgeDir
	}
	// Resolved here, before the child's isolated XDG_CACHE_HOME applies (#2789).
	if cache := opencodeallow.GrantedIncludeCacheRoot(); cache != "" {
		env[opencodeallow.EnvIncludeCacheDir] = cache
	}
	// The dispatch-time external-directory gate admits the same read-only
	// skills tree the permission map does (#2191).
	if root := openCodeReadOnlySkillsRoot(req.Run); root != "" {
		env[opencodeallow.EnvSkillsRoot] = root
	}
	reportOpenCodeRepository(os.Stderr, input.Repository)
	return &OpenCodeRun{
		SchemaVersion: OpenCodeConfigSchemaVersion,
		ConfigContent: built.Content,
		Env:           env,
		EnvWithhold:   OpenCodeEnvWithholdFor(req.Run.Model, built.Content),
		PluginDir:     filepath.Join(root, "config", "opencode", "nightgauge-plugin"),
		RunDir:        root,
		Home:          req.Home,
		NonLoopback:   built.NonLoopback,
		Endpoints:     openCodeEndpointIDList(input.Endpoints),
	}, nil
}

// openCodeEndpointIDList is the id of each endpoint, in order.
func openCodeEndpointIDList(endpoints []OpenCodeEndpoint) []string {
	ids := make([]string, 0, len(endpoints))
	for _, ep := range endpoints {
		ids = append(ids, ep.ID)
	}
	return ids
}

// openCodeIsolationFor is the isolation a dispatch of req gets in root.
func openCodeIsolationFor(req OpenCodeRunRequest, root string) OpenCodeIsolation {
	return OpenCodeIsolation{
		Root:              root,
		Home:              req.Home,
		Lookup:            req.Lookup,
		GOOS:              req.GOOS,
		MachineConfigDir:  req.MachineConfigDir,
		InheritUserConfig: req.Settings.InheritUserConfig,
	}
}

// reportOpenCodeRepository says on w what a prepared run is given from its
// repository, then each thing it is not given and why: one line for the
// steering and the MCP servers, and one per warning. It names files and
// servers, never a value.
func reportOpenCodeRepository(w io.Writer, repo codexprovision.OpenCodeProvision) {
	steering := "no steering file of the repository's own"
	if n := len(repo.Instructions); n > 0 {
		steering = "the repository's " + filepath.Base(repo.Instructions[0])
		if n > 1 {
			steering += fmt.Sprintf(" and %d file(s) it imports", n-1)
		}
	}
	names := make([]string, 0, len(repo.MCP))
	for name := range repo.MCP {
		names = append(names, name)
	}
	slices.Sort(names)
	var mcp string
	switch {
	case repo.McpSource == "":
		mcp = "no MCP server"
	case len(names) == 0:
		mcp = "no MCP server (" + repo.McpSource + " defines none)"
	default:
		mcp = "the MCP servers " + repo.McpSource + " defines: " + strings.Join(names, ", ")
	}
	fmt.Fprintf(w, "[opencode] this stage is given %s and Nightgauge's baseline steering as instructions, and %s\n", steering, mcp)
	for _, warning := range repo.Warnings {
		fmt.Fprintf(w, "[opencode] %s\n", warning)
	}
}

// writeOpenCodeRunFiles writes each file, mode 0600, into the root's
// Nightgauge directory, a 0700 directory that is refused if it is a symbolic
// link. Each file is written to a temporary name and renamed into place, so a
// link planted at the name is replaced, never followed, and a stage of the
// same run reading it sees the old content or the new.
func writeOpenCodeRunFiles(root string, files map[string]string) error {
	if len(files) == 0 {
		return nil
	}
	dir := filepath.Join(root, openCodeRunFilesDir)
	if _, err := ensurePrivateDir(dir); err != nil {
		return err
	}
	for path, content := range files {
		if filepath.Dir(path) != dir {
			return fmt.Errorf("opencode run root: %s is outside %s", path, dir)
		}
		tmp, err := os.CreateTemp(dir, ".write-*")
		if err != nil {
			return fmt.Errorf("opencode run root: %w", err)
		}
		_, writeErr := tmp.WriteString(content)
		closeErr := tmp.Close()
		if err := errors.Join(writeErr, closeErr); err != nil {
			_ = os.Remove(tmp.Name())
			return fmt.Errorf("opencode run root: %w", err)
		}
		if err := os.Chmod(tmp.Name(), 0o600); err != nil {
			_ = os.Remove(tmp.Name())
			return fmt.Errorf("opencode run root: %w", err)
		}
		if err := os.Rename(tmp.Name(), path); err != nil {
			_ = os.Remove(tmp.Name())
			return fmt.Errorf("opencode run root: %w", err)
		}
	}
	return nil
}
