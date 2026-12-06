package doctor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nightgauge/nightgauge/internal/adaptercompat"
	"github.com/nightgauge/nightgauge/internal/config"
	"github.com/nightgauge/nightgauge/internal/models"
)

// AdapterHealth is the deterministic, per-adapter section of the doctor report
// (Issue #4031). It captures only facts the Go binary can establish without an
// LLM and without provider auth round-trips: CLI binary presence + version,
// SDK/HTTP adapter configuration (API key / local-model env), and — for Codex —
// the MCP managed-block state in `config.toml`.
//
// Auth status (e.g. `codex login status`) is intentionally NOT probed here: the
// pipeline-start auth gate probes it through the SDK's `validateAdapterAuth`,
// keeping auth logic in one place (the SDK adapters) and this
// section fast + side-effect-light for skill preflight that parses
// `nightgauge doctor --adapters … --json`. The plain doctor's `ai_adapter`
// check does ask the default adapter's free login check (#3758); see
// adapterLoginFinding.
type AdapterHealth struct {
	Adapter    string            `json:"adapter"`           // requested name (e.g. "codex", "claude")
	Kind       string            `json:"kind"`              // "cli" | "sdk" | "http"
	Binary     string            `json:"binary,omitempty"`  // CLI binary name (cli kind)
	Installed  bool              `json:"installed"`         // cli: on PATH; sdk: api key set; http: model configured + bridge present
	Path       string            `json:"path,omitempty"`    // resolved binary path (cli kind)
	Version    string            `json:"version,omitempty"` // parsed semver from `<bin> --version`
	VersionOK  bool              `json:"version_ok"`        // version >= MinVersion (true when no floor)
	MinVersion string            `json:"min_version,omitempty"`
	Mcp        *AdapterMcpHealth `json:"mcp,omitempty"` // codex only
	// Model is the model id this adapter's health was assessed against: for
	// a kindCLI adapter with a wired model probe (#1274), the registry's
	// current leader for spec.modelProbeBand.
	Model string `json:"model,omitempty"`
	// ModelOK reports whether that model is actually usable: for kindCLI,
	// accepted rather than rejected by the live probe. Nil means no model check ran.
	ModelOK *bool `json:"model_ok,omitempty"`
	// Catalog is the live-vs-registry model catalog comparison for kindCLI
	// adapters with a wired catalog probe (#551; grok first-class). Nil means
	// either the adapter has no catalog probe wired (an explicit,
	// evidence-backed decision — see CatalogWarning), or the probe could not
	// run/parse — see CatalogWarning for why in that case too.
	Catalog *CatalogHealth `json:"catalog,omitempty"`
	// CatalogWarning explains a degraded or skipped catalog probe (CLI spawn
	// error, unauthenticated, unparseable output), a deliberate no-catalog
	// adapter spec (#604, prefixed "no catalog probe: " — claude/codex/gemini/
	// copilot today, see adapterSpec.catalogSkipReason), or reports the
	// inverse-drift warning (catalog offers a model the registry does not
	// mark served). Never causes OK=false by itself — only a confirmed
	// Catalog.Missing does.
	CatalogWarning string `json:"catalog_warning,omitempty"`
	OK             bool   `json:"ok"` // adapter is usable for its kind's primary requirement
	Remediation    string `json:"remediation,omitempty"`
	// Code is the ADR-025 code of the condition that makes the adapter not
	// usable, set exactly when OK is false (native_adapters.go). It keeps the
	// cause distinct: a refused opencode.binary pin or machine config is not
	// a binary missing from PATH (#1741).
	Code string `json:"code,omitempty"`
	// Warnings are findings that do not make the adapter unusable but that
	// the operator should act on. Each degrades the doctor's verdict.
	Warnings []string `json:"warnings,omitempty"`
	// Notes are facts a reader of the row needs, such as the directories a
	// run uses. They never change the verdict.
	Notes []string `json:"notes,omitempty"`
	// OpenCode is the opencode adapter's own section (#1627); nil for every
	// other adapter.
	OpenCode *OpenCodeHealth `json:"opencode,omitempty"`
	// Auth is which credential a run on this adapter uses, and a stored
	// provider key's budget (#3853). Nil on plain `doctor`, which never
	// reads the keychain, and for opencode, whose endpoints carry their own.
	Auth *AdapterAuth `json:"auth,omitempty"`
}

// CatalogHealth is the live-vs-registry model catalog comparison for a
// kindCLI adapter with a wired catalog probe (#551): the doctor shells the
// adapter's own catalog-listing command (e.g. `grok models`) and diffs the
// result against the registry's transports.cli.served facts for the
// adapter's provider (internal/models, CheckTransportServed's read-only
// sibling data). This catches the #532 drift class — the registry declares a
// model CLI-served but the live CLI catalog does not actually offer it —
// before a run spawns and fails mid-flight, and its inverse (the catalog
// offers a model the registry does not mark served, or omits entirely).
//
// This is the DETECTION half only. Enforcement at selection time
// (CheckTransportServed, fail-closed before spawn) landed in #579.
type CatalogHealth struct {
	Provider  string `json:"provider"`  // registry provider (models.ProviderForAdapter)
	Transport string `json:"transport"` // always "cli" today (models.TransportCLI)
	// Live is every model id the CLI's own catalog command reported.
	Live []string `json:"live"`
	// Default is the CLI's own reported default model id, when the catalog
	// output states one. Diagnostic only — never compared against anything.
	Default string `json:"default,omitempty"`
	// Missing lists registry models declared transports.cli.served=true for
	// Provider/Transport whose id is absent from Live — confirmed drift.
	// Non-empty Missing sets AdapterHealth.OK=false with a named Remediation.
	Missing []string `json:"missing,omitempty"`
	// Undeclared lists Live ids the registry does not mark served:true for
	// Provider/Transport (served:false, the model/transport key is
	// unexpressed, or the id has no registry entry at all) — the inverse
	// drift direction. Warning-only, via AdapterHealth.CatalogWarning; never
	// flips OK.
	Undeclared []string `json:"undeclared,omitempty"`
}

// AdapterMcpHealth describes the Codex MCP managed-block state (Issue #4025).
// MCP is informational — its absence never flips AdapterHealth.OK false, since
// Codex runs fine without the pipeline's MCP servers provisioned.
type AdapterMcpHealth struct {
	ConfigPath    string `json:"config_path"`    // $CODEX_HOME/config.toml (resolved)
	ConfigPresent bool   `json:"config_present"` // the file exists
	ManagedBlock  bool   `json:"managed_block"`  // the nightgauge managed MCP block is present
}

// adapterKind classifies how an adapter is invoked, which determines what
// "installed/configured" means for it.
type adapterKind string

const (
	kindCLI adapterKind = "cli" // spawns a CLI binary (claude, codex, gemini, copilot)
	kindSDK adapterKind = "sdk" // native SDK via API key (claude-sdk, gemini-sdk)
)

// codexManagedMcpBegin is the line-anchored marker the SDK CodexMcpProvisioner
// writes at the head of its managed `[mcp_servers.*]` block. MIRRORS
// CODEX_MCP_MANAGED_BEGIN in
// packages/nightgauge-sdk/src/context/codexMcpConfig.ts — keep in sync.
const codexManagedMcpBegin = "# >>> BEGIN NIGHTGAUGE MANAGED MCP >>>"

// adapterSpec is the declarative description of an adapter's health
// requirements. A kindCLI adapter's version floor and floor policy come from
// its compat manifest (internal/adaptercompat/manifests/<adapter>.json), never
// from a literal here; TestAdapterSpecConstants holds the two together.
type adapterSpec struct {
	binary      string      // CLI binary name (kindCLI only)
	kind        adapterKind //
	minVersion  string      // "" when no floor is enforced
	floorPolicy string      // the manifest's floor_policy (adaptercompat.FloorWarn or FloorFailClosed)
	apiKeyEnvs  []string    // kindSDK: any one present satisfies "configured"
	login       string      // kindCLI: the CLI's own login command, when it has one
	// authStatusArgs (kindCLI, #3758) is the CLI's free, no-model login check:
	// exit 0 means logged in, the contract the SDK's validateCLIAuth uses.
	// Unset when no such subcommand is known; that adapter gets no login check.
	authStatusArgs []string
	// authStatusSkipReason (kindCLI, #3767) records why a CLI has no
	// authStatusArgs, naming the captured evidence, in the same form as
	// catalogSkipReason. Exactly one of authStatusArgs/authStatusSkipReason is
	// set for every kindCLI adapter. It is declarative and not rendered: a
	// "no login check" line on every such row would give the operator nothing
	// to act on.
	authStatusSkipReason string
	mcp                  bool // codex: provisions an MCP managed block in config.toml
	// usableBelowFloor (kindCLI) reports a CLI below minVersion (VersionOK
	// false, a remediation naming the floor) and leaves it usable. It is
	// honoured only while floorPolicy is FloorWarn, so a fail_closed manifest
	// always wins. Without it, a CLI below its floor is not usable.
	usableBelowFloor bool
	// catalogArgs/catalogParser (#551): kindCLI adapters that can list their
	// own model catalog wire both — catalogArgs is the subcommand (e.g.
	// grok's {"models"}) and catalogParser turns its output into the live
	// model ids + the CLI's own reported default.
	catalogArgs   []string
	catalogParser func(output string) (ids []string, defaultID string, ok bool)
	// catalogSkipReason (#604) is set on kindCLI adapters that deliberately
	// leave catalogArgs/catalogParser unset: captured, real evidence (a
	// `--help` invocation, or the CLI's absence) showed no model-listing
	// command to build a parser against — see
	// testdata/no-catalog-cli-probes/README.md for the provenance. Exactly
	// one of catalogParser/catalogSkipReason is set for any kindCLI adapter;
	// TestAdapterSpecs_CatalogWiringIsMutuallyExclusive guards this. When
	// set, applyCatalogSkip surfaces it via AdapterHealth.CatalogWarning so
	// "no catalog probe" is always an explicit, explained state rather than
	// silently absent fields indistinguishable from "not gotten to yet."
	catalogSkipReason string
	// modelProbeBand / modelProbeArgs (#1274) wire a kindCLI adapter's
	// MODEL-VALIDITY probe: the cheapest invocation that makes the provider
	// accept or reject one concrete model id. A catalog probe cannot answer
	// this — the claude CLI has no listing command at all (catalogSkipReason
	// above), and even a listing would say the model exists without saying
	// this ORGANIZATION may use it.
	//
	// modelProbeBand names a registry BAND, not an id, so registering a new
	// band leader re-points the probe on the same commit that registers it.
	modelProbeBand string
	modelProbeArgs func(model string) []string
}

// adapterSpecs is keyed by canonical adapter name. The user-facing names from
// the VSCode extension (claude, codex, gemini, gemini-sdk, lm-studio, ollama,
// copilot) all resolve here after normalizeAdapterName.
var adapterSpecs = map[string]adapterSpec{
	// claude's floor is the oldest version a captured fixture backs, not a
	// version known to break, and claude is the default adapter: a claude
	// below it is reported and stays usable (usableBelowFloor).
	"claude-headless": {binary: "claude", kind: kindCLI,
		minVersion: compatMinVersion("claude-headless"), floorPolicy: compatFloorPolicy("claude-headless"),
		usableBelowFloor: true, login: "claude auth login", authStatusArgs: []string{"auth", "status"},
		catalogSkipReason: claudeNoCatalogReason, modelProbeBand: models.BandFable, modelProbeArgs: claudeModelProbeArgs},
	"claude-sdk": {kind: kindSDK, apiKeyEnvs: []string{"ANTHROPIC_API_KEY"}},
	"codex": {binary: "codex", kind: kindCLI,
		minVersion: compatMinVersion("codex"), floorPolicy: compatFloorPolicy("codex"),
		mcp: true, login: "codex login", authStatusArgs: []string{"login", "status"}, catalogSkipReason: codexNoCatalogReason},
	"gemini": {binary: "gemini", kind: kindCLI,
		minVersion: compatMinVersion("gemini"), floorPolicy: compatFloorPolicy("gemini"),
		catalogSkipReason: geminiNoCatalogReason, authStatusSkipReason: geminiNoAuthStatusReason},
	"gemini-sdk": {kind: kindSDK, apiKeyEnvs: []string{"GEMINI_API_KEY", "GOOGLE_API_KEY"}},
	"copilot": {binary: "copilot", kind: kindCLI,
		minVersion: compatMinVersion("copilot"), floorPolicy: compatFloorPolicy("copilot"),
		catalogSkipReason: copilotNoCatalogReason, authStatusSkipReason: copilotNoAuthStatusReason},
	"grok": {binary: "grok", kind: kindCLI,
		minVersion: compatMinVersion("grok"), floorPolicy: compatFloorPolicy("grok"),
		login:                "grok login",
		authStatusSkipReason: grokNoAuthStatusReason,
		catalogArgs:          []string{"models"}, catalogParser: parseGrokCatalog},
	// opencode is one adapter over many providers, so its row is its own
	// (checkOpenCode, opencode.go): the catalog probe runs `opencode models`
	// under the per-run config and looks for the configured provider/model,
	// rather than diffing against one registry provider's served models.
	"opencode": {binary: "opencode", kind: kindCLI,
		minVersion: compatMinVersion("opencode"), floorPolicy: compatFloorPolicy("opencode"),
		authStatusSkipReason: opencodeNoAuthStatusReason,
		catalogArgs:          []string{"models"}, catalogParser: parseOpenCodeCatalog},
}

// compatMinVersion and compatFloorPolicy read a CLI adapter's floor from its
// embedded compat manifest. When the embedded set fails to load they return
// "", so no floor is enforced and loadCompatManifests reports the failure as
// one failing row instead of the doctor panicking at package init.
func compatMinVersion(adapter string) string {
	m, _ := adaptercompat.Get(adapter)
	return m.MinVersion
}

func compatFloorPolicy(adapter string) string {
	m, _ := adaptercompat.Get(adapter)
	return m.FloorPolicy
}

// loadCompatManifests is the check behind that row; a variable so a test can
// stand in a failing load.
var loadCompatManifests = func() error {
	_, err := adaptercompat.Load()
	return err
}

// SwapCompatManifestLoadForTest makes CheckAdapters report the embedded
// compat manifests as failed to load with err until the returned function
// restores it. Exported so a test outside this package (e.g. the
// orchestrator's cap-hop row-selection regression, #1712) can exercise the
// "compat-manifests" failing row CheckAdapters prepends ahead of every
// requested adapter, without corrupting the real embedded manifests.
func SwapCompatManifestLoadForTest(err error) (restore func()) {
	prev := loadCompatManifests
	loadCompatManifests = func() error { return err }
	return func() { loadCompatManifests = prev }
}

// compatManifestRowName labels the row reporting a compat manifest that
// failed to load. It is not an adapter name.
const compatManifestRowName = "compat-manifests"

// No-catalog skip reasons (#604): each names the captured, real evidence
// backing the "no catalog probe" decision — never a guess. Full provenance
// (host, date, exact command, exit code) lives in
// testdata/no-catalog-cli-probes/README.md; codex-help.txt and
// claude-help.txt there are the verbatim captured `--help` outputs these
// reference.
const (
	codexNoCatalogReason = "codex CLI has no models/catalog listing command — `codex --help` " +
		"(codex-cli 0.145.0, captured 2026-08-16) lists only `-m/--model` to SELECT a model, " +
		"no subcommand that LISTS available ones (evidence: testdata/no-catalog-cli-probes/codex-help.txt). " +
		"Revisit if a future codex release adds one (#604)."
	claudeNoCatalogReason = "claude CLI has no models/catalog listing command — `claude --help` " +
		"(2.1.233, captured 2026-08-16) lists only `--model <model>` to SELECT a model, " +
		"no subcommand that LISTS available ones (evidence: testdata/no-catalog-cli-probes/claude-help.txt). " +
		"Revisit if a future claude release adds one (#604)."
	geminiNoCatalogReason = "no gemini CLI was installed on the machine used to capture doctor catalog-probe " +
		"evidence (2026-08-16, macOS 26.0/Darwin 27.0.0 arm64) — `gemini` was not on PATH and no global npm " +
		"package provided it, so no command/output shape exists to build a parser against " +
		"(evidence: testdata/no-catalog-cli-probes/README.md). Wire a probe once real gemini catalog-command " +
		"output is captured (#604)."
	copilotNoCatalogReason = "no functioning standalone Copilot CLI was found to capture doctor catalog-probe " +
		"evidence (2026-08-16) — the only `copilot` on this machine's PATH is a VS Code Copilot Chat extension " +
		"bootstrap shim that fails immediately without a real CLI installed (`Cannot find GitHub Copilot CLI`), " +
		"not a genuine CLI (evidence: testdata/no-catalog-cli-probes/copilot-help.txt). Wire a probe once real " +
		"copilot catalog-command output is captured (#604)."
)

// No-login-check skip reasons (#3767): each names the captured evidence that
// no free status subcommand exists whose exit code tracks login state. Full
// provenance lives in testdata/no-catalog-cli-probes/README.md.
const (
	geminiNoAuthStatusReason = "gemini CLI has no login-status subcommand — `gemini --help` (0.72.0, captured " +
		"2026-12-06) lists mcp, extensions, skills, hooks, gemma and models but no auth, status or whoami, and " +
		"`gemini auth status` is taken as a prompt by the default command: logged out it exits 41 asking for an " +
		"auth method, logged in it would send a model request " +
		"(evidence: testdata/no-catalog-cli-probes/gemini-help.txt). " +
		"Revisit if a future gemini release adds one (#3767)."
	copilotNoAuthStatusReason = "copilot CLI has no login-status subcommand — `copilot --help` (GitHub Copilot CLI " +
		"1.0.121, captured 2026-12-06) lists `login` but no logout, status or whoami, and `copilot auth status` " +
		"exits 1 with `Invalid command format` (evidence: testdata/no-catalog-cli-probes/copilot-cli-help.txt). " +
		"Revisit if a future copilot release adds one (#3767)."
	grokNoAuthStatusReason = "grok CLI has no login-status subcommand — `grok help` (grok 1.0.88, captured " +
		"2026-12-06) lists `login` and `logout` but no status or whoami, and `grok auth status` exits 2 with " +
		"`unrecognized subcommand` (evidence: testdata/no-catalog-cli-probes/grok-help.txt). " +
		"Revisit if a future grok release adds one (#3767)."
	opencodeNoAuthStatusReason = "opencode CLI has no login-status subcommand whose exit code tracks login state — " +
		"`opencode auth list` (opencode v2.4.2, captured 2026-12-06) prints `No authenticated integrations` " +
		"and exits 0, and opencode also authenticates from provider environment variables it does not list " +
		"(evidence: testdata/no-catalog-cli-probes/opencode-auth-list-no-integrations.txt). " +
		"Revisit if a future opencode release adds one (#3767)."
)

// adapterAliases maps user-facing aliases to the canonical adapterSpecs key,
// mirroring the execution registry's alias table.
var adapterAliases = map[string]string{
	"claude":          "claude-headless",
	"gemini-headless": "gemini",
	"grok-headless":   "grok",
	"xai":             "grok",
}

// AllAdapterNames returns every canonical adapter the doctor can health-check,
// in a stable display order (CLI adapters first, then SDK).
// Backs `doctor --adapters all`.
func AllAdapterNames() []string {
	return []string{
		"claude",
		"codex",
		"gemini",
		"copilot",
		"grok",
		"opencode",
		"claude-sdk",
		"gemini-sdk",
	}
}

// normalizeAdapterName lowercases, trims, and resolves aliases.
func normalizeAdapterName(name string) string {
	n := strings.ToLower(strings.TrimSpace(name))
	if canonical, ok := adapterAliases[n]; ok {
		return canonical
	}
	return n
}

// adapterProbe bundles the side-effecting dependencies so tests can inject
// fakes for binary lookup, the `--version` spawn, and filesystem reads.
type adapterProbe struct {
	lookPath   func(string) (string, error)
	runVersion func(path string) (string, error)                // combined output of `<path> --version`
	runCatalog func(path string, args []string) (string, error) // kindCLI: combined output of `<path> <catalogArgs...>` (#551)
	// runModelProbe is the kindCLI model-validity spawn (#1274). It is nil on
	// the DEFAULT probe on purpose: the always-on availability check
	// (aiAdapterFindings) runs on every plain `nightgauge doctor` and
	// must stay free, while this probe sends a real (tiny) request. Only the
	// opt-in `--adapters` path wires it — see CheckAdapters.
	runModelProbe func(path string, args []string) (string, error)
	// runAuthStatus (#3758) runs the CLI's free login check (authStatusArgs).
	// It sends no model request, so the default probe wires it.
	runAuthStatus func(path string, args []string) (string, error)
	readFile      func(string) ([]byte, error)
	getenv        func(string) string
	codexHome     string // resolved $CODEX_HOME (or ~/.codex); injectable for tests
	// opencode is the opencode row's dependencies (checkOpenCode). Its zero
	// value reads the enable gate as closed, so a probe that does not wire it
	// runs no OpenCode check.
	opencode openCodeProbe
	// auth resolves the provider-key outcome (#3853). Nil on the default
	// probe: only `--adapters` with a loaded config reads the keychain.
	auth *authProbe
}

// catalogProbeTimeout bounds the live catalog-listing spawn (#551), mirroring
// the doctor's other bounded CLI probes (doctor.go's binaryVersion, also 5s)
// so a hung/misbehaving adapter cannot stall `doctor --adapters`.
const catalogProbeTimeout = 5 * time.Second

func defaultAdapterProbe() adapterProbe {
	return adapterProbe{
		lookPath: exec.LookPath,
		runVersion: func(path string) (string, error) {
			out, err := exec.Command(path, "--version").CombinedOutput()
			return string(out), err
		},
		runCatalog: func(path string, args []string) (string, error) {
			ctx, cancel := context.WithTimeout(context.Background(), catalogProbeTimeout)
			defer cancel()
			out, err := exec.CommandContext(ctx, path, args...).CombinedOutput()
			return string(out), err
		},
		runAuthStatus: func(path string, args []string) (string, error) {
			ctx, cancel := context.WithTimeout(context.Background(), catalogProbeTimeout)
			defer cancel()
			out, err := exec.CommandContext(ctx, path, args...).CombinedOutput()
			if ctx.Err() != nil {
				return string(out), ctx.Err()
			}
			return string(out), err
		},
		readFile:  os.ReadFile,
		getenv:    os.Getenv,
		codexHome: resolveCodexHome(),
		opencode:  newOpenCodeProbe(),
	}
}

// resolveCodexHome mirrors the SDK CodexMcpProvisioner.resolveCodexHome:
// `$CODEX_HOME` when set, otherwise `~/.codex`.
func resolveCodexHome() string {
	if h := strings.TrimSpace(os.Getenv("CODEX_HOME")); h != "" {
		return h
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ".codex"
	}
	return filepath.Join(home, ".codex")
}

// newAdapterProbe constructs the probe used by the always-on adapter
// availability check. It is a variable so tests can substitute a fake without
// spawning real binaries or reading the developer's own environment.
var newAdapterProbe = defaultAdapterProbe

// aiAdapterFindings answers one question for the DEFAULT doctor run: can
// this machine run a pipeline stage at all?
//
// Before #862 the answer was never asked. The default check list covered the
// binary, gh, GitHub auth, config, the board and leaked machine state, but
// nothing about the agent that actually executes a stage — adapter health was
// reachable only through the opt-in `--adapters` flag, which a first-run user
// has no reason to pass. So a machine with no coding agent and no API key
// reported `Status: healthy — environment ready for pipeline operations` and
// exited 0, then failed at the first stage.
//
// Warning-only, never a required failure, for the same reason the per-adapter
// section is: `skills/_shared/PREFLIGHT.md` halts a skill immediately on exit
// 2, and PREFLIGHT runs INSIDE an agent session. If it is executing, an adapter
// is already running, so the only way this check could fire mid-run is a probe
// false negative — a CLI below the known-version floor, or one that does not
// answer `--version` the way the probe expects. Under exit 2 that would halt a
// run that was working. The defect being fixed is the false `healthy`, not the
// exit code.
//
// The probe short-circuits on the first usable adapter, so the common case
// costs one `lookPath` plus one `--version` spawn rather than nine.
//
// It also asks whether defaultAdapter is logged in (#3758), through the CLI's
// free auth-status subcommand: an installed but logged-out claude otherwise
// read as ready. That check spends no model request (#1274).
func aiAdapterFindings(probe adapterProbe, defaultAdapter string) ([]Finding, string) {
	for _, name := range AllAdapterNames() {
		if h := checkAdapter(name, probe); h.OK {
			detail := fmt.Sprintf("%s is usable", h.Adapter)
			dh := h
			if normalizeAdapterName(defaultAdapter) != normalizeAdapterName(name) {
				dh = checkAdapter(defaultAdapter, probe)
			}
			if f, ok := adapterLoginFinding(dh, probe); ok {
				return []Finding{f}, fmt.Sprintf("%s; %s is not logged in", detail, dh.Adapter)
			}
			return nil, detail
		}
	}
	const check, code = "ai_adapter", "NGD015"
	return []Finding{newFinding(check, code, SeverityWarning,
		"no usable AI coding agent found — the pipeline cannot run a stage",
		"no adapter answered the availability probe. Install the claude CLI (the supported default) or configure an adapter, "+
			"then run `nightgauge doctor --adapters all` for per-adapter detail.",
		map[string]string{"adapters_probed": strings.Join(AllAdapterNames(), ", ")},
		[]string{"none-usable"},
		manualRemedy("install", "Install or configure an AI coding agent", check,
			"Install the claude CLI (the supported default) or configure another adapter",
			"Run `nightgauge doctor --adapters all` for per-adapter detail"))}, "no usable AI coding agent"
}

// adapterLoginFinding reports NGD106 when h is an installed, usable CLI whose
// free auth-status check says it is logged out. Logged out means the command
// exited non-zero, or printed JSON with "loggedIn": false. A spawn failure, a
// timeout, or an "unknown command" answer from an older CLI is unknown, and
// unknown raises nothing: a false NGD106 would send the operator to log in
// when they already are.
func adapterLoginFinding(h AdapterHealth, probe adapterProbe) (Finding, bool) {
	spec, ok := adapterSpecs[normalizeAdapterName(h.Adapter)]
	if !ok || !h.OK || h.Path == "" || len(spec.authStatusArgs) == 0 || spec.login == "" || probe.runAuthStatus == nil {
		return Finding{}, false
	}
	out, err := probe.runAuthStatus(h.Path, spec.authStatusArgs)
	if !authStatusLoggedOut(out, err) {
		return Finding{}, false
	}
	const check = "ai_adapter"
	cause := "`" + spec.binary + " " + strings.Join(spec.authStatusArgs, " ") + "` reports the CLI is not logged in"
	if line := strings.TrimSpace(firstLine(strings.TrimSpace(out))); line != "" {
		if r := []rune(line); len(r) > 120 {
			line = string(r[:120]) + "…"
		}
		cause += ": " + line
	}
	return newFinding(check, codeAdapterModelRejected, SeverityWarning,
		"adapter "+h.Adapter+" is not logged in", cause,
		map[string]string{"adapter": h.Adapter, "binary": spec.binary, "path": h.Path},
		[]string{normalizeAdapterName(h.Adapter)}, loginRemedy(spec, check)), true
}

// authStatusLoggedOut reads an auth-status result; see adapterLoginFinding.
func authStatusLoggedOut(out string, err error) bool {
	lower := strings.ToLower(out)
	if strings.Contains(lower, "unknown command") || strings.Contains(lower, "unknown option") ||
		strings.Contains(lower, "unknown argument") {
		return false
	}
	if err != nil {
		var exitErr *exec.ExitError
		return errors.As(err, &exitErr)
	}
	var status struct {
		LoggedIn *bool `json:"loggedIn"`
	}
	if json.Unmarshal([]byte(strings.TrimSpace(out)), &status) == nil && status.LoggedIn != nil {
		return !*status.LoggedIn
	}
	return false
}

// doctorDefaultAdapter is the adapter a stage with no stage-specific entry
// runs on: NIGHTGAUGE_ADAPTER, then ui.core.adapter, else claude — the two
// global rungs of config.ResolveStageAdapter.
func doctorDefaultAdapter(cfg *config.Config, getenv func(string) string) string {
	if v := strings.TrimSpace(getenv("NIGHTGAUGE_ADAPTER")); v != "" {
		return v
	}
	if cfg != nil && cfg.UI != nil && cfg.UI.Core != nil {
		if v := strings.TrimSpace(cfg.UI.Core.Adapter); v != "" {
			return v
		}
	}
	return "claude"
}

// CheckAdapters returns deterministic health for each requested adapter, in the
// given order. Unknown adapter names yield an AdapterHealth with OK=false and a
// remediation naming the valid set, rather than being dropped silently.
//
// cfg, when non-nil, enables the auth section (#3853): the run's repository
// and the machine-tier provider-key scope come from it. Nil keeps the check
// keychain-free.
func CheckAdapters(names []string, cfg *config.Config) []AdapterHealth {
	probe := defaultAdapterProbe()
	probe.auth = newAuthProbe(cfg)
	// Wired here and NOT in defaultAdapterProbe: `--adapters` is the opt-in
	// diagnostic where spending one tiny request to learn whether the frontier
	// model is actually usable is the point. The plain `nightgauge doctor`
	// availability check shares defaultAdapterProbe and must stay free (#1274).
	probe.runModelProbe = func(path string, args []string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), modelProbeTimeout)
		defer cancel()
		out, err := exec.CommandContext(ctx, path, args...).CombinedOutput()
		return string(out), err
	}
	return checkAdaptersWithProbe(names, probe)
}

// checkAdaptersWithProbe probes the adapters concurrently, so `--adapters
// all` costs its slowest probe rather than the sum of them, and returns the
// rows in the requested order.
func checkAdaptersWithProbe(names []string, probe adapterProbe) []AdapterHealth {
	var out []AdapterHealth
	if err := loadCompatManifests(); err != nil {
		// The error names the manifest file and the field. Every CLI floor is
		// unset while it stands, which is why it leads the report.
		out = append(out, AdapterHealth{
			Adapter:     compatManifestRowName,
			OK:          false,
			Remediation: "Version floors are not enforced: " + err.Error(),
			Code:        codeAdapterCompat,
		})
	}
	rows := make([]AdapterHealth, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rows[i] = checkAdapter(name, probe)
		}()
	}
	wg.Wait()
	return append(out, rows...)
}

func checkAdapter(name string, probe adapterProbe) AdapterHealth {
	canonical := normalizeAdapterName(name)
	spec, ok := adapterSpecs[canonical]
	h := AdapterHealth{Adapter: strings.TrimSpace(name)}
	if err := config.RetiredAdapterError(name, "--adapters"); err != nil {
		h.OK = false
		h.Remediation = err.Error()
		h.Code = codeAdapterUnknown
		return h
	}
	if !ok {
		h.OK = false
		h.Remediation = "Unknown adapter; valid: " + strings.Join(AllAdapterNames(), ", ") + "."
		h.Code = codeAdapterUnknown
		return h
	}
	if canonical == "opencode" {
		return checkOpenCode(name, spec, probe)
	}
	h.Kind = string(spec.kind)

	switch spec.kind {
	case kindCLI:
		h.Binary = spec.binary
		h.MinVersion = spec.minVersion
		path, err := probe.lookPath(spec.binary)
		if err != nil {
			h.Installed = false
			h.VersionOK = false
			h.Remediation = "Install the " + spec.binary + " CLI and ensure it is on PATH."
		} else {
			h.Installed = true
			h.Path = path
			h.Version = parseAdapterVersion(probe.runVersion(path))
			h.VersionOK = versionMeetsFloor(h.Version, spec.minVersion)
			if !h.VersionOK {
				cur := h.Version
				if cur == "" {
					cur = "unknown"
				}
				h.Remediation = "Update " + spec.binary + " to >= " + spec.minVersion + " (current " + cur + ")."
			}
		}
		// Below its floor a CLI is not usable, unless its spec keeps it
		// usable under a warn floor; then VersionOK false and the remediation
		// above report the floor on an adapter that still runs.
		usableBelowFloor := spec.usableBelowFloor && spec.floorPolicy == adaptercompat.FloorWarn
		h.OK = h.Installed && (h.VersionOK || usableBelowFloor)
		switch {
		case !h.Installed:
			h.Code = codeAdapterNotInstalled
		case !h.OK:
			h.Code = codeAdapterBelowFloor
		}
		// The deeper probes run on every usable CLI, one below a floor it
		// stays usable under included. An adapter that is not usable is
		// already reported for that reason and gets no second complaint.
		if h.OK {
			switch {
			case spec.catalogParser != nil:
				applyCatalogProbe(&h, spec, canonical, probe)
			case spec.catalogSkipReason != "":
				applyCatalogSkip(&h, spec)
			}
			applyModelProbe(&h, spec, probe)
		}

	case kindSDK:
		h.Installed = anyEnvSet(probe.getenv, spec.apiKeyEnvs)
		h.VersionOK = true // no CLI floor for SDK adapters
		h.OK = h.Installed
		if !h.OK {
			h.Remediation = "Set one of: " + strings.Join(spec.apiKeyEnvs, ", ") + "."
			h.Code = codeAdapterKeyUnset
		}

	}

	applyAuth(&h, spec, canonical, probe)
	if spec.mcp {
		h.Mcp = checkCodexMcp(probe)
	}
	return h
}

// applyCatalogProbe runs a kindCLI adapter's live catalog-listing command
// (spec.catalogArgs, e.g. `grok models`) and diffs it against the registry's
// transports.cli.served facts for the adapter's provider (#551) — the
// detection half of the #532 drift class: the registry declares a model
// CLI-served but the CLI's own catalog does not actually offer it.
//
// checkAdapter calls it only on a usable adapter (binary present, and its
// version floor met or one it stays usable under) — an adapter that is
// already !OK gets no second, redundant complaint layered on top. Any failure to
// RUN or PARSE the catalog (spawn error, timeout, not authenticated,
// unrecognized output shape) degrades to CatalogWarning and never touches
// OK: only a confirmed comparison against a successfully parsed live catalog
// may fail the adapter, matching "never a hard doctor failure for a missing
// optional adapter."
func applyCatalogProbe(h *AdapterHealth, spec adapterSpec, canonical string, probe adapterProbe) {
	if probe.runCatalog == nil {
		return
	}
	cmdLabel := spec.binary + " " + strings.Join(spec.catalogArgs, " ")
	out, err := probe.runCatalog(h.Path, spec.catalogArgs)
	if err != nil {
		h.CatalogWarning = "could not run `" + cmdLabel +
			"` (adapter may not be installed correctly or authenticated): " + err.Error()
		return
	}
	ids, defaultID, ok := spec.catalogParser(out)
	if !ok {
		h.CatalogWarning = "could not parse `" + cmdLabel + "` output; skipping catalog drift check"
		return
	}

	provider := models.ProviderForAdapter(canonical)
	missing, undeclared := servedCLIModelDiff(provider, ids)
	h.Catalog = &CatalogHealth{
		Provider:   provider,
		Transport:  models.TransportCLI,
		Live:       ids,
		Default:    defaultID,
		Missing:    missing,
		Undeclared: undeclared,
	}

	if len(missing) > 0 {
		h.OK = false
		h.Code = codeAdapterCatalogDrift
		h.Remediation = "provider " + provider + " model(s) " + strings.Join(missing, ", ") +
			" are declared transports." + models.TransportCLI + ".served=true in the registry, but `" + cmdLabel +
			"` does not list them — confirm with `" + cmdLabel + "`, then correct the registry's transports." +
			models.TransportCLI + ".served fact if the CLI catalog changed (the #532 class)."
	}
	if len(undeclared) > 0 {
		warn := "`" + cmdLabel + "` catalog offers " + strings.Join(undeclared, ", ") +
			", which the registry does not mark transports." + models.TransportCLI + ".served=true for provider " +
			provider + " (served:false or unexpressed) — possible registry drift, the inverse of #532."
		if h.CatalogWarning != "" {
			h.CatalogWarning += "; " + warn
		} else {
			h.CatalogWarning = warn
		}
	}
}

// applyCatalogSkip records why a kindCLI adapter with no wired catalog probe
// (#604) has no Catalog: spec.catalogSkipReason names the captured, real
// evidence (a `--help` invocation showing no models/catalog command, or the
// CLI's absence entirely — see testdata/no-catalog-cli-probes/README.md)
// that justified marking it no-catalog rather than guessing at a shape. This
// keeps "no catalog probe" an explicit, explained state on every checkAdapter
// call for that adapter — never silently indistinguishable from a probe that
// simply has not been wired yet.
//
// Gated the same way as applyCatalogProbe (called only on a usable adapter)
// so an adapter that is already !OK for an unrelated reason (missing binary,
// a floor it is not usable below) gets no additional, redundant note layered
// on top — that failure is already reported via Installed/VersionOK/Remediation.
func applyCatalogSkip(h *AdapterHealth, spec adapterSpec) {
	h.CatalogWarning = "no catalog probe: " + spec.catalogSkipReason
}

// modelProbeTimeout bounds the model-validity spawn, matching the catalog
// probe's bound so one unresponsive CLI cannot stall `doctor --adapters`.
const modelProbeTimeout = 30 * time.Second

// claudeModelProbeArgs is the cheapest invocation that makes Anthropic accept
// or reject a concrete model id: a one-word non-interactive prompt. There is
// no free validity endpoint on the claude CLI — `--model` only SELECTS
// (claudeNoCatalogReason) — so the request itself is the check.
func claudeModelProbeArgs(model string) []string {
	return []string{"--model", model, "-p", "ok"}
}

// retentionRejectionMarker is the distinguishing phrase in Anthropic's
// data-retention refusal. Fable 5.1 is a Covered Model: an org or workspace
// configured for zero data retention is barred from it and every request
// returns `400 invalid_request_error`, on a machine where the CLI is
// installed, current, and authenticated. Matched on the retention phrase
// alone rather than the pair with the status code, because the code is the
// generic one every malformed request shares and carries no information here.
const retentionRejectionMarker = "data retention"

// retentionRejection reports whether a model probe failed because the caller's
// organization or workspace does not meet a Covered Model's data-retention
// requirement — as opposed to any of the other reasons a probe can fail
// (unauthenticated, offline, a genuinely wrong id).
//
// The distinction is the whole point of the check. Both produce a rejected
// model, but only one is fixed by changing a retention setting; reporting this
// as a generic model-validity failure sends the operator to look for a typo in
// an id that is spelled correctly (#1274).
func retentionRejection(output string) bool {
	return strings.Contains(strings.ToLower(output), retentionRejectionMarker)
}

// applyModelProbe runs a kindCLI adapter's model-validity probe against the
// current leader of spec.modelProbeBand and records whether the provider
// actually serves that model to THIS caller.
//
// Gated exactly like applyCatalogProbe: called only on a usable adapter (a
// claude below the floor it stays usable under included), and only when the
// probe is wired — nil runModelProbe is the plain-`doctor` path, which spends
// nothing. Like the catalog probe it never flips h.OK: a model the org cannot
// use is a real finding, but it is not "this adapter cannot run a stage" —
// every other band still dispatches. It is reported as a named remediation
// instead, after any floor remediation already on the row.
func applyModelProbe(h *AdapterHealth, spec adapterSpec, probe adapterProbe) {
	if probe.runModelProbe == nil || spec.modelProbeArgs == nil {
		return
	}
	m, ok := models.Get(spec.modelProbeBand)
	if !ok {
		return
	}
	h.Model = m.ID
	out, err := probe.runModelProbe(h.Path, spec.modelProbeArgs(m.ID))
	if err == nil && !retentionRejection(out) {
		h.ModelOK = boolPtr(true)
		return
	}
	h.ModelOK = boolPtr(false)
	var remediation string
	if retentionRejection(out) {
		remediation = m.ID + " is a Covered Model and this organization or workspace does not meet its " +
			"data-retention requirement, so every request to it returns 400 invalid_request_error. " +
			"Enable 30-day data retention for the organization or workspace (or ask Anthropic to authorize " +
			"zero-data-retention access), or pin a non-Covered model such as " + nonCoveredFallbackID() +
			" for the stages that route to the " + spec.modelProbeBand + " band. The " + spec.binary +
			" CLI itself is installed, current and authenticated — this is an account setting, not a bad model id."
	} else {
		remediation = spec.binary + " rejected model " + m.ID +
			"; confirm the id is served to this account with `" + spec.binary + " --model " + m.ID + " -p ok`."
		if strings.TrimSpace(out) != "" {
			remediation += " CLI said: " + strings.TrimSpace(out)
		}
	}
	if h.Remediation != "" {
		h.Remediation += "; " + remediation
	} else {
		h.Remediation = remediation
	}
}

// nonCoveredFallbackID names the strongest band below the probed one, read
// from the registry rather than restated, so the remediation never points at a
// model that has itself been superseded.
func nonCoveredFallbackID() string {
	if m, ok := models.Get(models.BandOpus); ok {
		return m.ID
	}
	return models.BandOpus
}

// servedCLIModelDiff compares a live CLI catalog against the registry's
// transports.cli.served facts for provider (#551). missing lists provider
// models declared served:true whose id is absent from live — confirmed
// drift. undeclared lists live ids the registry does not mark served:true
// for provider over the cli transport (served:false, the model/transport key
// unexpressed, or the id has no registry entry at all) — the inverse
// direction. Both are sorted for a deterministic report.
func servedCLIModelDiff(provider string, live []string) (missing, undeclared []string) {
	liveSet := make(map[string]bool, len(live))
	for _, id := range live {
		liveSet[id] = true
	}
	servedSet := make(map[string]bool)
	for _, m := range models.All() {
		if m.Provider != provider {
			continue
		}
		served, known := m.ServedByTransport(models.TransportCLI)
		if !known || !served {
			continue
		}
		servedSet[m.ID] = true
		if !liveSet[m.ID] {
			missing = append(missing, m.ID)
		}
	}
	for _, id := range live {
		if !servedSet[id] {
			undeclared = append(undeclared, id)
		}
	}
	sort.Strings(missing)
	sort.Strings(undeclared)
	return missing, undeclared
}

// grokDefaultModelRe extracts the id from grok's "Default model: <id>" line.
var grokDefaultModelRe = regexp.MustCompile(`(?m)^Default model:\s*(\S+)\s*$`)

// grokCatalogBulletRe matches one catalog entry line under "Available
// models:" — a leading `*` (the CLI's own default marker) or `-` bullet, the
// model id, and an optional trailing "(default)" annotation.
var grokCatalogBulletRe = regexp.MustCompile(`^[*-]\s+(\S+?)(?:\s+\(default\))?$`)

// parseGrokCatalog parses `grok models` output into the live model catalog
// plus the CLI's own reported default (#551). Observed shape (grok CLI
// 1.0.4, captured 2026-08-15 — testdata/grok-catalog/):
//
//	You are logged in with grok.com.
//
//	Default model: grok-4.6
//
//	Available models:
//	  * grok-4.6 (default)
//	  - grok-4.5
//
// The auth-status preamble line is deliberately NOT matched on: the catalog
// listing is free even when unauthenticated (confirmed live and recorded in
// testdata/grok-catalog/README.md), so parsing never branches on its
// wording — it scans past whatever that line says for "Available models:".
//
// ok=false when the "Available models:" section cannot be found, or is found
// with no parseable entries under it — a CLI output shape change the doctor
// must degrade on (CatalogWarning), not silently misread as an empty catalog
// (which would falsely report every served model as missing).
func parseGrokCatalog(output string) (ids []string, defaultID string, ok bool) {
	if m := grokDefaultModelRe.FindStringSubmatch(output); m != nil {
		defaultID = m[1]
	}
	inList := false
	found := false
	seen := make(map[string]bool)
	for _, line := range strings.Split(output, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if !inList {
			if strings.EqualFold(trimmed, "Available models:") {
				inList = true
				found = true
			}
			continue
		}
		m := grokCatalogBulletRe.FindStringSubmatch(trimmed)
		if m == nil {
			break // catalog list ended
		}
		id := m[1]
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	return ids, defaultID, found && len(ids) > 0
}

// checkCodexMcp reports whether Codex's config.toml exists and whether the
// nightgauge managed MCP block is present in it. Best-effort: a missing or
// unreadable file simply reports ConfigPresent=false.
func checkCodexMcp(probe adapterProbe) *AdapterMcpHealth {
	configPath := filepath.Join(probe.codexHome, "config.toml")
	mcp := &AdapterMcpHealth{ConfigPath: configPath}
	data, err := probe.readFile(configPath)
	if err != nil {
		return mcp
	}
	mcp.ConfigPresent = true
	mcp.ManagedBlock = lineHasMarker(string(data), codexManagedMcpBegin)
	return mcp
}

// lineHasMarker reports whether marker appears line-anchored in text, matching
// the SDK's lineAnchoredIndex (codexMcpConfig.ts) semantics EXACTLY: leading
// whitespace is allowed and the marker is matched as a prefix (the SDK regex
// `^[ \t]*${marker}` has no end-anchor), so a BEGIN line with trailing content
// still counts as present, just as the SDK's hasManagedMcpBlock would report.
func lineHasMarker(text, marker string) bool {
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimLeft(strings.TrimSuffix(line, "\r"), " \t")
		if strings.HasPrefix(trimmed, marker) {
			return true
		}
	}
	return false
}

func anyEnvSet(getenv func(string) string, keys []string) bool {
	for _, k := range keys {
		if strings.TrimSpace(getenv(k)) != "" {
			return true
		}
	}
	return false
}

// adapterVersionRe extracts the first dotted numeric version from `--version`
// output (e.g. "codex 0.112.0\n" → "0.112.0"). Mirrors the SDK
// verifyCLIInstalled regex /(\d+\.\d+\.\d+)/.
var adapterVersionRe = regexp.MustCompile(`(\d+\.\d+\.\d+)`)

func parseAdapterVersion(out string, err error) string {
	if err != nil {
		return ""
	}
	m := adapterVersionRe.FindString(out)
	return m
}

// versionMeetsFloor reports whether version >= min. An empty min means no floor
// (always true). An unparseable/empty version against a real floor is treated
// as failing — we cannot prove it meets the floor.
func versionMeetsFloor(version, min string) bool {
	if strings.TrimSpace(min) == "" {
		return true
	}
	if strings.TrimSpace(version) == "" {
		return false
	}
	cmp := compareDottedVersions(version, min)
	return cmp >= 0
}

// compareDottedVersions returns -1/0/1 for a<b / a==b / a>b across dot-separated
// numeric components, zero-padding the shorter to the longer length. Non-numeric
// components compare as 0. Self-contained to avoid coupling doctor to the
// release package's semver helper.
func compareDottedVersions(a, b string) int {
	pa := dottedParts(a)
	pb := dottedParts(b)
	n := len(pa)
	if len(pb) > n {
		n = len(pb)
	}
	for i := 0; i < n; i++ {
		var ai, bi int
		if i < len(pa) {
			ai = pa[i]
		}
		if i < len(pb) {
			bi = pb[i]
		}
		if ai < bi {
			return -1
		}
		if ai > bi {
			return 1
		}
	}
	return 0
}

func dottedParts(v string) []int {
	fields := strings.Split(strings.TrimSpace(v), ".")
	out := make([]int, 0, len(fields))
	for _, f := range fields {
		n, err := strconv.Atoi(strings.TrimSpace(f))
		if err != nil {
			n = 0
		}
		out = append(out, n)
	}
	return out
}

func boolPtr(v bool) *bool { return &v }

func catalogContains(ids []string, model string) bool {
	for _, id := range ids {
		if id == model {
			return true
		}
	}
	return false
}
