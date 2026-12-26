// Package models exposes the single-source model registry: identity, token
// pricing, and capability metadata for every evaluable model.
//
// The canonical source of truth is the SDK file
// packages/nightgauge-sdk/src/eval/model-registry.json. This package embeds
// a mirror (model-registry.json, kept in sync by scripts/sync-model-registry.sh);
// registry_test.go fails if the mirror drifts from the canonical file. Adding a
// model is one entry in the canonical JSON plus a sync.
//
// See docs/decisions/011-model-eval-system.md and Issue #4169.
package models

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

//go:embed model-registry.json
var registryJSON []byte

// Rates are USD per 1,000,000 tokens. Cache rates are optional (pointer) because
// not every provider bills them.
//
// Cache CREATION has two rates, not one (#358). Anthropic bills a cache write
// by the TTL it buys: 5-minute at 1.25x base input, 1-hour at 2.0x. The CLI
// reports which pool a write landed in via
// usage.cache_creation.{ephemeral_5m,ephemeral_1h}_input_tokens, and a single
// blended rate mis-prices every run — a 1h-heavy stage by 1.6x on the cache
// pool alone. A nil pointer means the provider does not bill that pool.
type Rates struct {
	Input     float64  `json:"input"`
	Output    float64  `json:"output"`
	CacheRead *float64 `json:"cache_read,omitempty"`
	// CacheCreation5m prices writes with a 5-minute TTL (1.25x base input).
	CacheCreation5m *float64 `json:"cache_creation_5m,omitempty"`
	// CacheCreation1h prices writes with a 1-hour TTL (2.0x base input).
	CacheCreation1h *float64 `json:"cache_creation_1h,omitempty"`
}

// PromptLengthTier is a second rate card for requests with a long prompt. Rates
// is the full published card, not a multiplier, and it applies to a whole
// request whose prompt (input + cache reads + cache writes) is strictly over
// OverPromptTokens. The loaders require it to price exactly the pools the base
// card prices.
type PromptLengthTier struct {
	OverPromptTokens int   `json:"over_prompt_tokens"`
	Rates            Rates `json:"rates"`
}

// UnmarshalJSON rejects what the SDK's strict schema rejects and plain decoding
// would hide: an unknown key, a null cache rate, and an absent threshold, input
// or output rate, which would read as 0 and price that pool at $0.
func (p *PromptLengthTier) UnmarshalJSON(data []byte) error {
	var wire struct {
		OverPromptTokens *int `json:"over_prompt_tokens"`
		Rates            *struct {
			Input           *float64 `json:"input"`
			Output          *float64 `json:"output"`
			CacheRead       *float64 `json:"cache_read"`
			CacheCreation5m *float64 `json:"cache_creation_5m"`
			CacheCreation1h *float64 `json:"cache_creation_1h"`
		} `json:"rates"`
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&wire); err != nil {
		return err
	}
	switch {
	case wire.OverPromptTokens == nil:
		return errors.New("over_prompt_tokens is missing")
	case wire.Rates == nil:
		return errors.New("rates is missing")
	case wire.Rates.Input == nil:
		return errors.New("rates.input is missing")
	case wire.Rates.Output == nil:
		return errors.New("rates.output is missing")
	}
	var raw struct {
		Rates map[string]json.RawMessage `json:"rates"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	for name, value := range raw.Rates {
		if string(value) == "null" {
			return fmt.Errorf("rates.%s is null", name)
		}
	}
	*p = PromptLengthTier{
		OverPromptTokens: *wire.OverPromptTokens,
		Rates: Rates{
			Input:           *wire.Rates.Input,
			Output:          *wire.Rates.Output,
			CacheRead:       wire.Rates.CacheRead,
			CacheCreation5m: wire.Rates.CacheCreation5m,
			CacheCreation1h: wire.Rates.CacheCreation1h,
		},
	}
	return nil
}

// Transport names — the closed set of transports a registry model can be
// reached through. Mirrors TRANSPORTS in the SDK (modelEvalSchemas.ts, #578).
// Which adapter consults which transport is NOT a blanket "doctor kind"
// rule — it is the explicit, per-adapter adapter_transports table (#600);
// see TransportForAdapter and the registry JSON's $schema_note for why
// gemini-sdk is pinned to cli despite its kindSDK doctor classification.
const (
	TransportCLI = "cli"
	TransportAPI = "api"
)

// Rate provenance values — where a rate card's figures came from. Mirrors
// RATE_PROVENANCES in the SDK (modelEvalSchemas.ts, #578).
const (
	// RateProvenanceMeasured: a controlled live billing measurement on the
	// transport in use (e.g. the #531/#570 Grok Build CLI measurement).
	RateProvenanceMeasured = "measured"
	// RateProvenanceList: transcribed from the vendor's published price sheet.
	RateProvenanceList = "list"
	// RateProvenanceSubscription: flat-rate traffic where 0 is a design
	// decision, not a price (copilot).
	RateProvenanceSubscription = "subscription"
	// RateProvenancePlaceholder: a recorded figure that is not a vendor price
	// at all (never-listed research previews, provider-neutral fixtures).
	RateProvenancePlaceholder = "placeholder"
)

// TransportFacts mirrors the SDK TransportFactsSchema (#578): per-transport
// reachability plus an optional live-check citation and an optional
// transport-specific rate card.
//
// Served=false is a positive fact — "exists at the provider, unreachable
// through this transport" (the #532 class). An entirely ABSENT transport key
// on a model is the unexpressed (pending) state and must never be read as
// either served or unserved.
type TransportFacts struct {
	Served bool `json:"served"`
	// Verified is the YYYY-MM-DD date of the last live catalog/billing check;
	// empty means the fact is declared, not verified.
	Verified string `json:"verified,omitempty"`
	// Evidence cites the live check (e.g. "grok models catalog listing, grok
	// CLI 1.0.4").
	Evidence string `json:"evidence,omitempty"`
	// Rates is the transport-specific rate card; nil inherits the model's
	// top-level card (the two-rate-card reality #570 documents).
	Rates *Rates `json:"rates,omitempty"`
	// RateProvenance is REQUIRED whenever Rates is present — mustLoad asserts
	// it, like band uniqueness.
	RateProvenance string `json:"rate_provenance,omitempty"`
}

// ModelDescriptor mirrors the SDK ModelDescriptor (modelEvalSchemas.ts).
type ModelDescriptor struct {
	ID       string `json:"id"`
	Provider string `json:"provider"`
	// Tiers is the list of cross-provider capability BANDS the model serves.
	// Band names reuse the canonical routing tiers (haiku/sonnet/opus/fable)
	// but are provider-neutral: a provider without a fable-equivalent maps
	// fable to its strongest model. At most one non-deprecated model per
	// (provider, band) — enforced by mustLoad.
	Tiers           []string `json:"tiers,omitempty"`
	DisplayName     string   `json:"display_name"`
	ConcreteVersion string   `json:"concrete_version"`
	Rates           Rates    `json:"rates"`
	// PromptLengthTier is the rate card for requests over a prompt length. Nil
	// means none is recorded, so Rates prices every request; it does not say the
	// vendor publishes none.
	PromptLengthTier *PromptLengthTier `json:"prompt_length_tier,omitempty"`
	// RateProvenance states where the top-level (default) rate card's figures
	// came from (#578): measured | list | subscription | placeholder.
	RateProvenance string `json:"rate_provenance,omitempty"`
	// Transports maps a transport (TransportCLI | TransportAPI) to its
	// reachability facts (#578). A missing key is an UNEXPRESSED (pending)
	// fact, never an implicit served=false. Selection paths consult these via
	// CheckTransportServed (#579) rather than reading the map directly.
	Transports map[string]TransportFacts `json:"transports,omitempty"`
	// SupportedEfforts: an empty slice is a positive declaration ("this model
	// has no effort axis", e.g. Haiku 4.5), not missing data — the canonical schema
	// requires the field, so unknown is descriptor-absence, never `[]` (#336).
	SupportedEfforts []string `json:"supported_efforts"`
	ContextWindow    int      `json:"context_window"`
	Deprecated       bool     `json:"deprecated,omitempty"`
	// Replacement is the current id callers should migrate to (deprecated models).
	Replacement string `json:"replacement,omitempty"`
	// OpenCodeFallback is the id a band dispatches through the opencode adapter
	// in this model's place, while OpenCode's pinned models catalog does not
	// list this one (ADR-022 § 17). Empty when the catalog lists it.
	OpenCodeFallback string `json:"opencode_fallback,omitempty"`
	// Recommended marks the provider's default for its strongest band (UI hint).
	Recommended bool `json:"recommended,omitempty"`
	// ResearchPreview excludes the model from default catalog/UI listings.
	ResearchPreview bool `json:"research_preview,omitempty"`
	// Behavior carries factual runtime properties of the model. Optional:
	// models without it (and every local model, which has no entry at all)
	// behave exactly as before.
	Behavior *Behavior `json:"behavior,omitempty"`
}

// ThinkingDisableNever is the ThinkingDisableMaxEffort value meaning the model
// rejects disabled thinking at EVERY effort, so no effort can be named as the
// ceiling. Empty already means the opposite (unconstrained), which is why this
// needs its own value rather than an absent field: Fable 5 returns a 400 for
// disabled thinking at any effort, and describing that by omission would tell
// the interlock the pairing is always legal.
const ThinkingDisableNever = "never"

// Propensity levels. Coarse on purpose (#77) — these are revisable claims from
// vendor documentation, and a numeric score would imply precision the evidence
// does not support. PropensityNormal is also what an undeclared axis reads as.
const (
	PropensityLow    = "low"
	PropensityNormal = "normal"
	PropensityHigh   = "high"
)

// Propensity mirrors the SDK Propensity: how readily the model does a thing
// unbidden. An empty axis means undeclared, which reads as PropensityNormal.
type Propensity struct {
	// Verification is how readily the model checks its own work unasked.
	Verification string `json:"verification,omitempty"`
	// Delegation is how readily the model hands work to subagents.
	Delegation string `json:"delegation,omitempty"`
	// Narration is how much the model narrates progress between tool calls.
	Narration string `json:"narration,omitempty"`
}

// Behavior holds factual, vendor-documented runtime properties — never prose
// and never judgment. Anything here must be checkable against the provider's
// own documentation.
type Behavior struct {
	// ThinkingDefault is "on" or "off": whether the model reasons by default
	// with no thinking parameter set. Opus 5 flipped this to "on".
	ThinkingDefault string `json:"thinking_default,omitempty"`
	// ThinkingDisableMaxEffort is the highest effort level at which thinking
	// may be disabled, or ThinkingDisableNever. Empty means unconstrained (the
	// pre-Opus-5 behavior, where the two settings were independent). On Opus 5
	// this is "high": disabling thinking at xhigh or max is a 400 from the API.
	ThinkingDisableMaxEffort string `json:"thinking_disable_max_effort,omitempty"`
	// EffortDefault is the provider's default effort when none is requested.
	EffortDefault string `json:"effort_default,omitempty"`
	// MaxOutputTokens bounds thinking AND response text together, so a stage
	// running at high effort needs headroom here or it truncates.
	MaxOutputTokens int `json:"max_output_tokens,omitempty"`
	// Propensity carries the coarse dispositions skill overlays act on.
	Propensity *Propensity `json:"propensity,omitempty"`
}

// HasTier reports whether the model serves the given capability band.
func (m ModelDescriptor) HasTier(tier string) bool {
	for _, t := range m.Tiers {
		if t == tier {
			return true
		}
	}
	return false
}

type registryFile struct {
	Version string `json:"version"`
	// EffortLevels is the effort ladder as DATA (#578) — must equal
	// EffortOrder exactly; mustLoad asserts it.
	EffortLevels []string          `json:"effort_levels"`
	Models       []ModelDescriptor `json:"models"`
	// AdapterTransports is the single-authority per-adapter transport-axis
	// mapping (#600): which transport's reachability facts gate a CLOSED-set
	// adapter's model preflight. Mirrors the SDK's identically-named JSON
	// field, consumed there via transportForAdapter (modelRegistry.ts).
	AdapterTransports map[string]string `json:"adapter_transports"`
}

var registry, adapterTransports = mustLoad()

// closedTransportAdapters is the exact set of adapters whose model preflight
// consults a transport fact — the Go mirror of the SDK's ADAPTER_MODEL_POLICY
// "closed" kind entries with a transport check wired in (codex.go, grok.go,
// gemini_models.go). mustLoad asserts adapter_transports declares exactly
// this set so a new closed adapter forces a deliberate mapping decision
// instead of silently falling through.
var closedTransportAdapters = []string{"codex", "gemini", "gemini-sdk", "grok"}

func mustLoad() ([]ModelDescriptor, map[string]string) {
	loaded, transports, err := parseRegistry(registryJSON)
	if err != nil {
		panic(fmt.Sprintf("model registry: %v", err))
	}
	return loaded, transports
}

// parseRegistry decodes and validates a registry file. Its errors name the
// model at fault.
func parseRegistry(data []byte) ([]ModelDescriptor, map[string]string, error) {
	var rf struct {
		registryFile
		// Shadows registryFile.Models, so each entry decodes with its model named.
		Models []json.RawMessage `json:"models"`
	}
	if err := json.Unmarshal(data, &rf); err != nil {
		return nil, nil, fmt.Errorf("invalid JSON: %w", err)
	}
	for _, entry := range rf.Models {
		m, err := decodeModel(entry)
		if err != nil {
			return nil, nil, err
		}
		rf.registryFile.Models = append(rf.registryFile.Models, m)
	}
	return validateRegistry(rf.registryFile)
}

// decodeModel decodes one registry entry and names the model in its error;
// encoding/json alone reports only the struct field. It is not an UnmarshalJSON
// method on ModelDescriptor, because that would drop a caller's
// DisallowUnknownFields.
func decodeModel(data []byte) (ModelDescriptor, error) {
	var m ModelDescriptor
	err := json.Unmarshal(data, &m)
	// Best effort: when err is set, it is the error to report.
	var raw struct {
		ID               string          `json:"id"`
		PromptLengthTier json.RawMessage `json:"prompt_length_tier"`
	}
	_ = json.Unmarshal(data, &raw)
	if err == nil && string(raw.PromptLengthTier) == "null" {
		// Decodes as "no tier"; the SDK schema rejects it.
		err = errors.New("prompt_length_tier is null")
	}
	if err != nil {
		return ModelDescriptor{}, fmt.Errorf("model %q: %w", raw.ID, err)
	}
	return m, nil
}

// validateRegistry runs every loader-level assert on a decoded registry.
func validateRegistry(rf registryFile) ([]ModelDescriptor, map[string]string, error) {
	if err := validateEffortLevels(rf.EffortLevels); err != nil {
		return nil, nil, err
	}
	if err := validateAxisFields(rf.Models); err != nil {
		return nil, nil, err
	}
	if err := validatePromptLengthTiers(rf.Models); err != nil {
		return nil, nil, err
	}
	if err := validateTransportsGraduated(rf.Models); err != nil {
		return nil, nil, err
	}
	if err := validateAdapterTransports(rf.AdapterTransports); err != nil {
		return nil, nil, err
	}
	seen := make(map[string]bool, len(rf.Models))
	bands := make(map[string]bool)
	for _, m := range rf.Models {
		if seen[m.ID] {
			return nil, nil, fmt.Errorf("duplicate model id %q", m.ID)
		}
		seen[m.ID] = true
		// Tier-band resolution must be deterministic: at most one
		// non-deprecated model may serve a given (provider, band) pair.
		if m.Deprecated {
			continue
		}
		for _, tier := range m.Tiers {
			key := m.Provider + "/" + tier
			if bands[key] {
				return nil, nil, fmt.Errorf("duplicate non-deprecated band %q (%s)", key, m.ID)
			}
			bands[key] = true
		}
	}
	return rf.Models, rf.AdapterTransports, nil
}

// validateEffortLevels is the loader-level assert (#578) tying the data
// authority to the compiled ladder: the registry's effort_levels declaration
// must equal EffortOrder exactly — order as much as membership, because the
// ladder is ascending reasoning depth and effortIndex compares positions in
// it. Mirrors assertEffortLevelsMatchAuthority in the SDK modelRegistry.ts.
func validateEffortLevels(levels []string) error {
	if len(levels) != len(EffortOrder) {
		return fmt.Errorf("effort_levels %v must equal the effort ladder %v exactly", levels, EffortOrder)
	}
	for i, l := range levels {
		if l != EffortOrder[i] {
			return fmt.Errorf("effort_levels %v must equal the effort ladder %v exactly", levels, EffortOrder)
		}
	}
	return nil
}

// validatePromptLengthTiers is the loader-level assert on prompt_length_tier:
// the threshold is positive, no rate is negative, and the card prices exactly
// the cache pools the base card prices, because an absent rate prices at $0.
// Mirrors assertPromptLengthTiersPriceBasePools and PromptLengthTierSchema in
// the SDK.
func validatePromptLengthTiers(models []ModelDescriptor) error {
	for _, m := range models {
		tier := m.PromptLengthTier
		if tier == nil {
			continue
		}
		if tier.OverPromptTokens <= 0 {
			return fmt.Errorf("%s: prompt_length_tier.over_prompt_tokens %d is not a positive integer",
				m.ID, tier.OverPromptTokens)
		}
		if tier.Rates.Input < 0 {
			return fmt.Errorf("%s: prompt_length_tier.rates.input %v is negative", m.ID, tier.Rates.Input)
		}
		if tier.Rates.Output < 0 {
			return fmt.Errorf("%s: prompt_length_tier.rates.output %v is negative", m.ID, tier.Rates.Output)
		}
		for _, pool := range []struct {
			name       string
			base, tier *float64
		}{
			{"cache_read", m.Rates.CacheRead, tier.Rates.CacheRead},
			{"cache_creation_5m", m.Rates.CacheCreation5m, tier.Rates.CacheCreation5m},
			{"cache_creation_1h", m.Rates.CacheCreation1h, tier.Rates.CacheCreation1h},
		} {
			switch {
			case pool.base != nil && pool.tier == nil:
				return fmt.Errorf("%s: prompt_length_tier.rates omits %s, which the base card prices", m.ID, pool.name)
			case pool.base == nil && pool.tier != nil:
				return fmt.Errorf("%s: prompt_length_tier.rates prices %s, which the base card does not", m.ID, pool.name)
			case pool.tier != nil && *pool.tier < 0:
				return fmt.Errorf("%s: prompt_length_tier.rates.%s %v is negative", m.ID, pool.name, *pool.tier)
			}
		}
	}
	return nil
}

func validRateProvenance(p string) bool {
	switch p {
	case RateProvenanceMeasured, RateProvenanceList, RateProvenanceSubscription, RateProvenancePlaceholder:
		return true
	}
	return false
}

// validateAxisFields is the loader-level assert (#578) on the axis fields the
// Zod layer enforces structurally: transports keys must come from the closed
// cli|api set, rate_provenance values from the closed provenance set, and a
// per-transport rate card without provenance is an unattributable figure —
// rate_provenance is mandatory wherever transport rates appear (mirrors
// assertTransportRatesCarryProvenance in the SDK modelRegistry.ts).
func validateAxisFields(models []ModelDescriptor) error {
	for _, m := range models {
		if m.RateProvenance != "" && !validRateProvenance(m.RateProvenance) {
			return fmt.Errorf("%s: rate_provenance %q is not one of measured|list|subscription|placeholder",
				m.ID, m.RateProvenance)
		}
		for transport, facts := range m.Transports {
			if transport != TransportCLI && transport != TransportAPI {
				return fmt.Errorf("%s: transports key %q is not in the closed set cli|api", m.ID, transport)
			}
			if facts.Rates != nil && facts.RateProvenance == "" {
				return fmt.Errorf("%s: transports.%s declares rates without rate_provenance — "+
					"every transport rate card must state where its figures came from", m.ID, transport)
			}
			if facts.RateProvenance != "" && !validRateProvenance(facts.RateProvenance) {
				return fmt.Errorf("%s: transports.%s rate_provenance %q is not one of measured|list|subscription|placeholder",
					m.ID, transport, facts.RateProvenance)
			}
		}
	}
	return nil
}

// validateTransportsGraduated is the loader-level graduation assert (#600):
// every NON-DEPRECATED entry must declare at least one transports fact. The
// additive fail-open behavior ServedByTransport/CheckTransportServed give an
// absent transport key exists for entries whose reachability genuinely has
// not been assessed yet — today that is exactly the deprecated openai/google
// ids (unverified CLI reachability) and the vendor-x-pro fixture (kept
// deprecated specifically so it still exercises that branch). A non-deprecated
// entry with NO transports block at all would mean a model still being routed
// to has never been assessed for reachability on any transport — that must
// fail LOUD at load time, naming the entry, rather than silently reading as
// "served" through selection.
func validateTransportsGraduated(models []ModelDescriptor) error {
	for _, m := range models {
		if m.Deprecated {
			continue
		}
		if len(m.Transports) == 0 {
			return fmt.Errorf(
				"%s: non-deprecated entry declares no transports block — every non-deprecated "+
					"entry must state at least one transport's reachability facts (#600); "+
					"mark it deprecated if reachability is genuinely unassessed, or add transports facts",
				m.ID,
			)
		}
	}
	return nil
}

// validateAdapterTransports is the loader-level assert (#600) on the
// single-authority adapter→transport mapping: adapter_transports must declare
// EXACTLY the closed-transport-adapter set (membership, not just a superset —
// a stale or missing entry is a silent drift risk identical to band
// uniqueness), and every value must be a member of the closed cli|api set.
func validateAdapterTransports(table map[string]string) error {
	seen := make(map[string]bool, len(closedTransportAdapters))
	for adapter, transport := range table {
		if transport != TransportCLI && transport != TransportAPI {
			return fmt.Errorf(
				"adapter_transports[%q] = %q is not in the closed set cli|api", adapter, transport)
		}
		seen[adapter] = true
	}
	for _, adapter := range closedTransportAdapters {
		if !seen[adapter] {
			return fmt.Errorf(
				"adapter_transports is missing required closed-set adapter %q", adapter)
		}
	}
	if len(table) != len(closedTransportAdapters) {
		return fmt.Errorf(
			"adapter_transports has %d entries, want exactly the %d closed-set adapters %v",
			len(table), len(closedTransportAdapters), closedTransportAdapters)
	}
	return nil
}

// TransportForAdapter resolves the single-authority transport axis (#600) a
// CLOSED-set adapter's model preflight must consult — e.g. "gemini-sdk" →
// "cli", because the Go gemini-sdk adapter genuinely spawns the agentic
// gemini CLI (see adapter_transports' $schema_note for the full rationale).
// known=false means adapter is not in the closed-transport-adapter set; OPEN
// adapters and unrecognized names never had a transport check to make.
func TransportForAdapter(adapter string) (transport string, known bool) {
	t, ok := adapterTransports[adapter]
	return t, ok
}

// All returns every model in the registry (including deprecated ones, kept for
// historical cost replay).
func All() []ModelDescriptor { return registry }

// Get resolves a model by concrete id (exact, provider-agnostic — ids are
// globally unique), then by tier alias (haiku/sonnet/opus/fable) → the
// current non-deprecated ANTHROPIC model of that tier. Anthropic is the
// default provider because bare tier names are the pipeline's canonical
// routing currency; use Resolve for another provider's band.
func Get(idOrTier string) (ModelDescriptor, bool) {
	return Resolve("anthropic", idOrTier)
}

// Resolve resolves a model for a provider: by concrete id (exact,
// provider-agnostic), then by tier band within the provider → the current
// non-deprecated model serving that band (#56). Local providers
// (ollama/lm-studio) have no registry entries by design, so every tier
// lookup against them misses — callers fall back to the configured local
// model and unknown-model $0 costing.
func Resolve(provider, idOrTier string) (ModelDescriptor, bool) {
	for _, m := range registry {
		if m.ID == idOrTier {
			return m, true
		}
	}
	for _, m := range registry {
		if m.Provider == provider && !m.Deprecated && m.HasTier(idOrTier) {
			return m, true
		}
	}
	return ModelDescriptor{}, false
}

// WithSuccessors returns ids plus every model that replaces one of them,
// followed along Replacement. A deprecated model is never selected
// automatically, so an exclusion naming one can only mean the line it led:
// without this, registering a successor would silently lift the exclusion.
// Mirrors withSuccessors in the SDK modelRegistry.ts.
func WithSuccessors(ids []string) []string {
	var out []string
	for _, id := range ids {
		for id != "" && !slices.Contains(out, id) {
			out = append(out, id)
			next := ""
			for _, m := range registry {
				if m.ID == id {
					next = m.Replacement
					break
				}
			}
			id = next
		}
	}
	return out
}

// ProviderForAdapter maps an execution adapter name to its registry
// provider: a registered adapter (claude-headless, claude-sdk, codex, gemini,
// gemini-sdk, grok, copilot) or an alias either layer accepts for one (claude,
// gemini-headless, grok-headless and xai in the Go adapter registry; github
// and gh for copilot in the SDK's), so an alias is never "other" while the
// adapter it names has a provider. Unknown adapters map to "other", which has
// no tier bands. opencode is "other" here: its model decides its provider
// (ProviderFor). Mirrors providerForAdapter in the SDK modelRegistry.ts.
func ProviderForAdapter(adapter string) string {
	switch {
	case adapter == "claude" || strings.HasPrefix(adapter, "claude-"):
		return "anthropic"
	case adapter == "codex":
		return "openai"
	case adapter == "gemini" || adapter == "gemini-sdk" || adapter == "gemini-headless":
		return "google"
	case adapter == "grok" || adapter == "xai" || strings.HasPrefix(adapter, "grok-"):
		return "xai"
	case adapter == "copilot" || adapter == "github" || adapter == "gh":
		return "copilot"
	// lm-studio and ollama are no longer adapters (#2128), but serving
	// providers flow through here too (a RunResult's ModelProvider), so each
	// stays its own provider. lmstudio, the retired adapter alias, is no
	// provider name and stays "other".
	case adapter == "ollama", adapter == "lm-studio":
		return adapter
	default:
		return "other"
	}
}

// openCodeAdapter is the one multi-provider adapter: the model it runs, not
// its name, decides the provider (ADR-022).
const openCodeAdapter = "opencode"

// ProviderFor maps an execution adapter and the model it dispatches to the
// provider that serves the model. For opencode the provider comes from the
// model's provider key (ParseOpenCodeModel). Every other adapter serves one
// provider, so its answer is ProviderForAdapter's, whatever the model. Callers
// that need the serving provider rather than the executing adapter use this.
// Mirrors providerFor in the SDK modelRegistry.ts.
func ProviderFor(adapter, model string) string {
	if adapter == openCodeAdapter {
		provider, _, _ := ParseOpenCodeModel(model)
		return provider
	}
	return ProviderForAdapter(adapter)
}

// IsLocalProvider reports whether p is a provider whose models run on a server
// the operator runs (lm-studio, ollama). It is the single authority for that
// question: "other" is never local, so an unrecognized provider can never be
// priced as a local $0. Mirrors isLocalProvider in the SDK modelRegistry.ts.
func IsLocalProvider(p string) bool {
	return p == "lm-studio" || p == "ollama"
}

// openCodeProviders is ADR-022 § 1's normalization table: the OpenCode
// provider keys Nightgauge recognizes and the registry provider each one
// names. Every other key normalizes to "other". Declared endpoint ids
// (#1678, #1679) are resolved to their endpoint's provider ahead of this
// table; until then a key such as lmstudio-remote is "other".
var openCodeProviders = map[string]string{
	"lmstudio":  "lm-studio",
	"ollama":    "ollama",
	"anthropic": "anthropic",
	"openai":    "openai",
	"xai":       "xai",
	"google":    "google",
}

// openCodeProviderKeyRE is the shape of an OpenCode provider key, and of an
// operator endpoint id, which becomes one (ADR-022 § Multiple local
// endpoints): lowercase letters, digits and '-'. No leading dash, so the value
// can never read as a flag; no dot, so a host name or an address can never be
// used as a key.
var openCodeProviderKeyRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// ValidOpenCodeProviderKey reports whether key, the part of an OpenCode model
// before its first slash, is a well-formed provider key. It is the one rule
// for a key: the parser here and the opencode adapter's pre-spawn model check
// both use it, so they cannot disagree on what a well-formed model is.
func ValidOpenCodeProviderKey(key string) bool {
	return openCodeProviderKeyRE.MatchString(key)
}

// ValidOpenCodeModelID reports whether id, the part of an OpenCode model after
// its first slash, is a well-formed model id: non-empty, not starting with '-'
// (so it can never read as a flag), and free of whitespace and control
// characters. Like ValidOpenCodeProviderKey, the one rule both the parser and
// the opencode adapter use.
func ValidOpenCodeModelID(id string) bool {
	return id != "" && !strings.HasPrefix(id, "-") && strings.IndexFunc(id, isSpaceOrControl) < 0
}

// splitOpenCodeModel splits a model the way OpenCode reads -m: on the FIRST
// slash, so "lmstudio/qwen/qwen3.8-27b" is key "lmstudio" and model id
// "qwen/qwen3.8-27b". ok is false for a malformed model: no slash, a key that
// is not a provider-key shape (surrounding whitespace and upper case
// included), or a model id that is empty, starts with '-', or contains
// whitespace or a control character. The input is never trimmed.
func splitOpenCodeModel(raw string) (key, id string, ok bool) {
	key, id, qualified := strings.Cut(raw, "/")
	if !qualified || !ValidOpenCodeProviderKey(key) || !ValidOpenCodeModelID(id) {
		return "", "", false
	}
	return key, id, true
}

func isSpaceOrControl(r rune) bool {
	return unicode.IsSpace(r) || unicode.IsControl(r)
}

// ParseOpenCodeModel derives the provider of an opencode model id (ADR-022
// § 1). provider is the normalized registry provider of the key before the
// first slash, and "other" for any key outside the normalization table.
// bareID is the model id after that slash. upstream is raw, unchanged.
//
// Malformed input (empty, no slash, an empty key or id, surrounding
// whitespace, a mixed-case key) is provider "other" with an empty bareID. A
// bare id is never qualified to a provider.
//
// upstream is a record of what was dispatched. It is never a pricing, overlay
// or provider lookup key: those use provider and bareID.
func ParseOpenCodeModel(raw string) (provider, bareID, upstream string) {
	key, id, ok := splitOpenCodeModel(raw)
	if !ok {
		return "other", "", raw
	}
	if p, known := openCodeProviders[key]; known {
		return p, id, raw
	}
	return "other", id, raw
}

// DispatchModelFor returns the model to pass on the adapter's -m flag for a
// stage whose model is bandOrID. configuredModel is the operator's configured
// default for a multi-provider adapter (opencode.model, ADR-022 § 7), a
// "<provider>/<model>"; it may be empty.
//
// For opencode:
//   - a "<provider>/<model>" stage model is returned unchanged;
//   - an empty stage model returns configuredModel;
//   - a band is resolved against configuredModel's provider: a local provider
//     returns configuredModel, since the configured local model serves every
//     band, and a hosted provider returns "<provider>/<id>" for the registry
//     model serving that band, or for its OpenCodeFallback while OpenCode's
//     pinned catalog does not list it;
//   - anything else is an error: a bare id (a registry id included) is never
//     qualified to a provider, a provider with no model in the band cannot
//     serve it, and a band with no configured provider has none to resolve
//     against.
//
// The result is never a band name or a bare id. Every other adapter serves
// one provider and resolves bands itself, so bandOrID is returned unchanged.
// Mirrors dispatchModelFor in the SDK modelRegistry.ts.
func DispatchModelFor(adapter, bandOrID, configuredModel string) (string, error) {
	if adapter != openCodeAdapter {
		return bandOrID, nil
	}
	if strings.Contains(bandOrID, "/") {
		if _, _, ok := splitOpenCodeModel(bandOrID); !ok {
			return "", fmt.Errorf("model %q is not a valid <provider>/<model> for the %s adapter", bandOrID, adapter)
		}
		return bandOrID, nil
	}
	if bandOrID != "" && !slices.Contains(BandsAscending, bandOrID) {
		return "", fmt.Errorf(
			"model %q names no provider, and the %s adapter never infers one: name it as <provider>/<model>",
			bandOrID, adapter)
	}
	key, _, ok := splitOpenCodeModel(configuredModel)
	if !ok {
		return "", fmt.Errorf(
			"the %s adapter has no provider to resolve stage model %q against: "+
				"name the stage model as <provider>/<model>, or configure a <provider>/<model> default (opencode.model)",
			adapter, bandOrID)
	}
	if bandOrID == "" {
		return configuredModel, nil
	}
	provider, _, _ := ParseOpenCodeModel(configuredModel)
	if IsLocalProvider(provider) {
		return configuredModel, nil
	}
	if m, found := Resolve(provider, bandOrID); found && m.Provider == provider {
		if m.OpenCodeFallback != "" {
			return key + "/" + m.OpenCodeFallback, nil
		}
		return key + "/" + m.ID, nil
	}
	return "", fmt.Errorf(
		"provider %q of the configured model %q has no registry model in band %q: name the stage model as <provider>/<model>",
		provider, configuredModel, bandOrID)
}

// ServedByTransport reports the model's transports[transport].served fact.
// known=false means the transport key (or the whole transports map) is
// ABSENT — the unexpressed/pending state (#578) — and callers must never
// read that as implicit unserved: only an explicit false is a positive
// unreachability fact (#579 AC4). served is meaningless when known is false.
func (m ModelDescriptor) ServedByTransport(transport string) (served bool, known bool) {
	if m.Transports == nil {
		return false, false
	}
	facts, ok := m.Transports[transport]
	if !ok {
		return false, false
	}
	return facts.Served, true
}

// TransportUnreachableError is the classified fail-closed error for #579: a
// model exists in the registry under the requested id/tier but is not
// reachable through the dispatching adapter's transport. The message
// deliberately contains the literal phrase "invalid model" so it classifies
// under the EXISTING terminalkind `model_unavailable` rule (table.json
// "invalid model" clause) — reusing the established classified-error
// convention (#591 adapter_auth_failed, #533's taxonomy) instead of inventing
// a parallel mechanism.
type TransportUnreachableError struct {
	Provider  string
	Model     string
	Transport string
}

func (e *TransportUnreachableError) Error() string {
	return fmt.Sprintf(
		"invalid model %q for provider %q: not served over the %q transport "+
			"(transports.%s.served=false) — choose a served model or dispatch through a transport that serves it",
		e.Model, e.Provider, e.Transport, e.Transport,
	)
}

// CheckTransportServed is the transport-aware selection entry point (#579):
// selection paths (adapter model validators) must call this instead of bare
// Resolve, so a model the dispatching transport cannot reach fails closed
// BEFORE spawn with a classified error naming provider, model, and transport
// — rather than resolving silently and reaching the CLI unchecked (#552's
// exact gap). Resolve itself is untouched and keeps serving non-selection
// callers (effort validation, propensity/behavior lookups, cost replay) that
// have no transport to reason about.
//
// Resolution is Resolve's exact concrete-id-then-tier rule; only the outcome
// is reinterpreted through the transport fact:
//   - ok=false, err=nil:  no such id/tier in the registry — Resolve's
//     ordinary miss, unchanged. Callers keep their own closed-set handling
//     for this case (e.g. "unknown model, valid models: …").
//   - ok=true, err=nil:   found and selectable through transport — the fact
//     is explicit true, OR the transport key (or the whole transports map)
//     is absent, the unexpressed/pending state that must fail OPEN with
//     today's behavior (#579 AC4).
//   - ok=true, err!=nil:  found, but transports[transport] explicitly
//     declares served:false — m is the zero value; err is a
//     *TransportUnreachableError naming provider, model, and transport.
func CheckTransportServed(provider, transport, idOrTier string) (m ModelDescriptor, ok bool, err error) {
	resolved, found := Resolve(provider, idOrTier)
	if !found {
		return ModelDescriptor{}, false, nil
	}
	if served, known := resolved.ServedByTransport(transport); known && !served {
		return ModelDescriptor{}, true, &TransportUnreachableError{
			Provider:  resolved.Provider,
			Model:     resolved.ID,
			Transport: transport,
		}
	}
	return resolved, true, nil
}

// RawJSON returns the embedded canonical registry bytes (used by parity tests).
func RawJSON() []byte { return registryJSON }

// EffortOrder is the effort ladder in ascending reasoning depth. Mirrors
// EFFORT_LEVELS in the SDK (modelEvalSchemas.ts).
var EffortOrder = []string{"low", "medium", "high", "xhigh", "max"}

func effortIndex(effort string) int {
	for i, e := range EffortOrder {
		if e == effort {
			return i
		}
	}
	return -1
}

// ThinkingDisableConflict reports whether disabling thinking is invalid for
// this model at the given effort, and returns the highest effort at which
// disabling IS allowed.
//
// Opus 5 made these two settings interdependent: `thinking: {"type":
// "disabled"}` is accepted only at effort `high` or below, and the pairing
// returns a 400 at `xhigh`/`max`. That is a breaking change from Opus 4.8,
// where the settings were independent — so a configuration that worked for
// years starts failing the moment the opus band moves.
//
// The rule is data, not a model-name check: a future model with different
// limits needs a registry edit, not a code change. Models with no constraint
// declared (and unknown/local models, which have no entry) never conflict.
//
// ThinkingDisableNever conflicts at every effort — Fable 5 rejects disabled
// thinking outright, so there is no effort low enough to make the pairing
// legal. Callers must not render maxAllowed as "lower the effort to X"
// without checking for that value first.
func (m ModelDescriptor) ThinkingDisableConflict(effort string) (conflict bool, maxAllowed string) {
	if m.Behavior == nil || m.Behavior.ThinkingDisableMaxEffort == "" {
		return false, ""
	}
	declared := m.Behavior.ThinkingDisableMaxEffort
	if declared == ThinkingDisableNever {
		return true, ThinkingDisableNever
	}
	limit := effortIndex(declared)
	requested := effortIndex(effort)
	if limit < 0 || requested < 0 {
		return false, declared
	}
	return requested > limit, declared
}

// ─── Typed behavior accessors (#77) ──────────────────────────────────────────
//
// Consumers (skill render, the resolver interlock) read behavior through these
// rather than reaching into the registry JSON or nil-checking Behavior twice.
// Every one is total: an undeclared fact returns the neutral value, so a model
// with no behavior block — and every unknown/local model, which has no entry
// at all — behaves exactly as it did before the block existed.

// ThinkingOnByDefault reports whether the model reasons with no thinking
// parameter set. Undeclared reads as false, which is the pre-Opus-5 behavior.
func (m ModelDescriptor) ThinkingOnByDefault() bool {
	return m.Behavior != nil && m.Behavior.ThinkingDefault == "on"
}

// EffortDefault is the provider's default effort, or "" when undeclared.
func (m ModelDescriptor) EffortDefault() string {
	if m.Behavior == nil {
		return ""
	}
	return m.Behavior.EffortDefault
}

// MaxOutputTokens bounds thinking and response text together, or 0 when
// undeclared. Callers treat 0 as "no documented ceiling", not as "zero".
func (m ModelDescriptor) MaxOutputTokens() int {
	if m.Behavior == nil {
		return 0
	}
	return m.Behavior.MaxOutputTokens
}

// VerificationPropensity reports how readily the model checks its own work.
func (m ModelDescriptor) VerificationPropensity() string {
	if m.Behavior == nil || m.Behavior.Propensity == nil {
		return PropensityNormal
	}
	return propensityOrNormal(m.Behavior.Propensity.Verification)
}

// DelegationPropensity reports how readily the model uses subagents.
func (m ModelDescriptor) DelegationPropensity() string {
	if m.Behavior == nil || m.Behavior.Propensity == nil {
		return PropensityNormal
	}
	return propensityOrNormal(m.Behavior.Propensity.Delegation)
}

// NarrationPropensity reports how much the model narrates progress.
func (m ModelDescriptor) NarrationPropensity() string {
	if m.Behavior == nil || m.Behavior.Propensity == nil {
		return PropensityNormal
	}
	return propensityOrNormal(m.Behavior.Propensity.Narration)
}

func propensityOrNormal(v string) string {
	if v == "" {
		return PropensityNormal
	}
	return v
}
