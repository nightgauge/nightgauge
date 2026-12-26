// Package tokens tracks token budgets and cost estimation for pipeline runs.
package tokens

import (
	"fmt"
	"strings"
	"sync"

	"github.com/nightgauge/nightgauge/internal/models"
)

// Budget tracks token usage against a budget for a pipeline run.
type Budget struct {
	mu sync.Mutex

	// Limits
	MaxInputTokens  int
	MaxOutputTokens int
	MaxCostUSD      float64

	// Usage
	InputTokens  int
	OutputTokens int
	CostUSD      float64

	// Per-stage tracking
	StageUsage map[string]*StageTokens
}

// StageTokens records per-stage token consumption.
type StageTokens struct {
	InputTokens  int     `json:"inputTokens"`
	OutputTokens int     `json:"outputTokens"`
	CostUSD      float64 `json:"costUsd"`
}

// NewBudget creates a token budget with the given limits.
func NewBudget(maxInput, maxOutput int, maxCost float64) *Budget {
	return &Budget{
		MaxInputTokens:  maxInput,
		MaxOutputTokens: maxOutput,
		MaxCostUSD:      maxCost,
		StageUsage:      make(map[string]*StageTokens),
	}
}

// DefaultBudget returns a standard budget for a single pipeline run.
func DefaultBudget() *Budget {
	return NewBudget(200_000, 100_000, 5.00)
}

// Record adds token usage for a stage.
func (b *Budget) Record(stage string, input, output int, cost float64) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.InputTokens += input
	b.OutputTokens += output
	b.CostUSD += cost

	usage, ok := b.StageUsage[stage]
	if !ok {
		usage = &StageTokens{}
		b.StageUsage[stage] = usage
	}
	usage.InputTokens += input
	usage.OutputTokens += output
	usage.CostUSD += cost
}

// Remaining returns tokens and cost remaining in the budget.
func (b *Budget) Remaining() (inputLeft, outputLeft int, costLeft float64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.MaxInputTokens - b.InputTokens,
		b.MaxOutputTokens - b.OutputTokens,
		b.MaxCostUSD - b.CostUSD
}

// IsExhausted returns true if any budget dimension is exceeded.
func (b *Budget) IsExhausted() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.InputTokens >= b.MaxInputTokens ||
		b.OutputTokens >= b.MaxOutputTokens ||
		b.CostUSD >= b.MaxCostUSD
}

// UsagePct returns the percentage of budget consumed (0-100).
func (b *Budget) UsagePct() float64 {
	b.mu.Lock()
	defer b.mu.Unlock()

	inputPct := safePct(b.InputTokens, b.MaxInputTokens)
	outputPct := safePct(b.OutputTokens, b.MaxOutputTokens)
	costPct := safePctFloat(b.CostUSD, b.MaxCostUSD)

	// Return the highest utilization
	max := inputPct
	if outputPct > max {
		max = outputPct
	}
	if costPct > max {
		max = costPct
	}
	return max
}

// Summary returns a human-readable budget summary.
func (b *Budget) Summary() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return fmt.Sprintf("tokens: %d/%d in, %d/%d out | cost: $%.2f/$%.2f",
		b.InputTokens, b.MaxInputTokens,
		b.OutputTokens, b.MaxOutputTokens,
		b.CostUSD, b.MaxCostUSD)
}

// TokenCounts is one stage's billable token usage, split by the pools the
// vendor prices separately. Cache fields are zero-valued for callers that have
// no cache data, which is the honest reading: nothing was cached.
type TokenCounts struct {
	Input  int
	Output int
	// CacheRead is tokens served from an existing cache entry.
	CacheRead int
	// CacheCreation5m is cache writes bought with a 5-minute TTL.
	CacheCreation5m int
	// CacheCreation1h is cache writes bought with a 1-hour TTL.
	CacheCreation1h int
}

// NormalizeCacheCreation reconciles an optional TTL split with its flat
// cache-write total. Explicit split counts are preserved; any unclassified
// remainder is assigned to the cheaper 5-minute tier so no observed tokens are
// lost and computed cost remains a conservative floor.
func NormalizeCacheCreation(total, fiveMinute, oneHour int) (int, int) {
	fiveMinute = max(fiveMinute, 0)
	oneHour = max(oneHour, 0)
	if remainder := total - fiveMinute - oneHour; remainder > 0 {
		fiveMinute += remainder
	}
	return fiveMinute, oneHour
}

// CalculateCost returns the USD cost for the given model and token counts.
//
// Rates come from the single-source model registry (internal/models, canonical
// in packages/nightgauge-sdk/src/eval/model-registry.json). Models unknown to
// the registry cost a truthful $0 — never a fabricated tier default — because
// the only unknown ids in practice are user-configured local models
// (ollama/lm-studio), whose marginal cost IS zero (#56). Deprecated models
// (e.g. claude-opus-4-7, claude-sonnet-4-6) remain in the registry for
// historical cost replay. See #4169.
//
// All four billable pools are priced (#358). Cache dominates real agentic
// usage — on the captured haiku stage in internal/execution/testdata, cache
// read and cache creation are 88.9% of the bill (99.2% of the tokens), so an
// input+output-only formula under-reported that stage by 9x. A model whose
// registry entry omits a cache rate contributes $0 for that pool, matching the
// unknown-model shape.
//
// CONVENTION for unsplit cache-creation totals: a caller that knows only a
// single combined cache-creation count must put it in CacheCreation5m. That is
// the cheaper tier, so the resulting estimate is a floor rather than an
// overstatement. Claude's stream parser supplies the real split; this
// convention remains for adapters and historical inputs that expose only a
// flat total.
//
// t is an AGGREGATE, which does not say how long each request's prompt was, so
// this function and CalculateCostFor always use the base card, never a model's
// prompt_length_tier. IsAggregateCostFloorFor says when that figure may be low;
// CalculateRequestsCostFor prices known requests.
func CalculateCost(model string, t TokenCounts) float64 {
	d, ok := models.Get(model)
	if !ok {
		return 0
	}
	return priceCounts(d.Rates, t)
}

// CalculateCostFor prices a stage's tokens at the rates of the provider that
// served its model, and reports whether the figure is a priced one.
//
// For every adapter but opencode the provider is the one the adapter maps to
// (#585), not CalculateCost's anthropic default. CalculateCost's
// models.Get(model) == models.Resolve("anthropic", model) is only correct
// when the serving adapter genuinely IS Anthropic's. Every other caller in
// the pipeline dispatches a bare routing-tier alias ("haiku", "sonnet",
// "opus") whenever the CLI's own stream never reported a served model back,
// and Get/Resolve's provider default silently priced that alias at
// claude-sonnet's $3/$15 (or claude-haiku's $1/$5) even when the stage was
// actually served by grok-4.6 at $0.34/$1.02. Observed live on run 01a007d5
// (issue #583): feature-planning stamped $2.8989 (exactly the anthropic
// sonnet rate) for tokens that price at ~$0.26 under grok's own rates, an
// ~11x overstatement that poisons cost-per-success history and makes grok
// look an order of magnitude more expensive than it is.
//
// adapter == "" keeps CalculateCost's existing anthropic default: a caller
// that carries no adapter context gets byte-identical behavior rather than
// silently degrading to the providerless "other" path.
//
// opencode serves many providers, so its model, not its name, decides the
// provider (ADR-022 § 3, openCodePricingDescriptor).
//
// stamped reports whether cost is a priced figure:
//   - true when (provider, model) resolved a registry rate.
//   - true, cost 0, for the local providers (models.IsLocalProvider): they
//     carry no registry rows BY DESIGN because no provider bills them (#56),
//     so that zero is an honest answer, not a gap.
//   - false for every other unresolved (provider, model) pair: a REAL
//     (billed) provider whose concrete model this call could not price. The
//     caller MUST record this as explicitly unstamped/incomplete: never
//     fabricate a zero as if it were a priced answer, and never fall back to
//     another provider's rates (matches #528's cost criterion).
func CalculateCostFor(adapter, model string, t TokenCounts) (cost float64, stamped bool) {
	d, priced, stamped := pricingDescriptor(adapter, model)
	if !priced {
		return 0, stamped
	}
	return priceCounts(d.Rates, t), true
}

// CalculateRequestsCostFor prices a list of requests one (adapter, model)
// served, each on the card its own prompt length selects: the model's
// prompt_length_tier card strictly above the threshold, the base card
// otherwise. The model resolves, and stamped reads, as in CalculateCostFor.
// Mirrors the SDK's computeRequestsCostUsd.
func CalculateRequestsCostFor(adapter, model string, requests []TokenCounts) (cost float64, stamped bool) {
	d, priced, stamped := pricingDescriptor(adapter, model)
	if !priced {
		return 0, stamped
	}
	for _, t := range requests {
		rates := d.Rates
		if overPromptLengthTier(d, t) {
			rates = d.PromptLengthTier.Rates
		}
		cost += priceCounts(rates, t)
	}
	return cost, true
}

// IsAggregateCostFloorFor reports whether CalculateCostFor's figure for these
// aggregate counts is a floor: the model has a prompt_length_tier and the
// aggregate prompt is over its threshold, so some request may have billed on
// the higher card. The real cost MAY be higher, not must be: many short
// requests also sum past the threshold. False means only that no DECLARED tier
// is crossed, not that the figure is exact; a local or unresolved model is
// always false. Mirrors the SDK's isAggregateCostFloor.
func IsAggregateCostFloorFor(adapter, model string, t TokenCounts) bool {
	d, priced, _ := pricingDescriptor(adapter, model)
	return priced && overPromptLengthTier(d, t)
}

// overPromptLengthTier reports whether t's prompt (input + cache reads + cache
// writes) is over d's prompt_length_tier threshold.
func overPromptLengthTier(d models.ModelDescriptor, t TokenCounts) bool {
	prompt := t.Input + t.CacheRead + t.CacheCreation5m + t.CacheCreation1h
	return d.PromptLengthTier != nil && prompt > d.PromptLengthTier.OverPromptTokens
}

// pricingDescriptor resolves the registry entry that prices (adapter, model).
// priced reports whether there is one. stamped is CalculateCostFor's result:
// true without an entry only for a local model, whose zero is a real price.
func pricingDescriptor(adapter, model string) (d models.ModelDescriptor, priced, stamped bool) {
	if adapter == openCodeAdapter {
		return openCodePricingDescriptor(model)
	}
	provider := pricingProvider(adapter, model)
	if d, ok := models.Resolve(provider, model); ok {
		return d, true, true
	}
	return models.ModelDescriptor{}, false, models.IsLocalProvider(provider)
}

// openCodeAdapter is the one multi-provider adapter (ADR-022).
const openCodeAdapter = "opencode"

// openCodePricingDescriptor is pricingDescriptor for an opencode stage
// (ADR-022 § 3). A model served by a local provider is a stamped zero, except an
// Ollama cloud model (models.IsOllamaCloudModel), which is unstamped. A hosted
// model is priced at the registry rates of its bare id, and only when the
// registry lists that id under the same provider: an "other" key such as openrouter bills by its own rates,
// even for a model id the registry knows. Everything else is unstamped, and
// OpenCode's own part.cost never enters: it comes from OpenCode's catalog,
// not from the bill, and reads 0 for a provider it holds no price for.
func openCodePricingDescriptor(model string) (d models.ModelDescriptor, priced, stamped bool) {
	provider, id := openCodeServing(model)
	if provider == "ollama" && models.IsOllamaCloudModel(id) {
		// Served by Ollama's hosted service through the local API, so no
		// stamped zero (ADR-022 § 3, #1679); the registry prices no such id.
		return models.ModelDescriptor{}, false, false
	}
	if models.IsLocalProvider(provider) {
		return models.ModelDescriptor{}, false, true
	}
	d, priced = registryModel(provider, id)
	return d, priced, priced
}

// openCodeServing reads an opencode model in either form a stage carries and
// returns the provider that serves it and the model id under that provider.
//
//   - The -m value is "<key>/<id>", split on the first slash, whose key
//     models.ProviderFor normalizes ("lmstudio" is "lm-studio").
//   - The recorded form (ADR-022 § 2) writes a registry model as its bare id,
//     which is never a valid -m, and a local model under its normalized
//     provider ("lm-studio/<id>"), which is never a key Nightgauge injects.
//
// A bare id the registry does not list returns "", "".
func openCodeServing(model string) (provider, id string) {
	if !strings.Contains(model, "/") {
		for _, d := range models.All() {
			if d.ID == model {
				return d.Provider, d.ID
			}
		}
		return "", ""
	}
	if key, rest, _ := strings.Cut(model, "/"); models.IsLocalProvider(key) && rest != "" {
		return key, rest
	}
	provider = models.ProviderFor(openCodeAdapter, model)
	_, id, _ = models.ParseOpenCodeModel(model)
	return provider, id
}

// registryModel is the registry entry whose id is exactly id and whose
// provider is provider. A tier band never matches, and neither does an id the
// registry lists under another provider.
func registryModel(provider, id string) (models.ModelDescriptor, bool) {
	if provider == "" || id == "" {
		return models.ModelDescriptor{}, false
	}
	d, ok := models.Resolve(provider, id)
	if !ok || d.ID != id || d.Provider != provider {
		return models.ModelDescriptor{}, false
	}
	return d, true
}

// pricingProvider is the single adapter→rate-card mapping this package prices
// a single-provider adapter through. "" is the anthropic default: the Go
// layer's own default adapter (claude-headless) is an anthropic one, so a
// caller carrying no adapter context keeps the historical behavior instead of
// silently degrading to the providerless "other" path.
func pricingProvider(adapter, model string) string {
	if adapter == "" {
		return "anthropic"
	}
	return models.ProviderFor(adapter, model)
}

// ModelForProviderBand translates a model id chosen by a PROVIDER-BLIND caller
// into the model the given provider actually serves for the same capability
// band.
//
// internal/intelligence/routing.Router.Route takes no adapter, so it recommends
// an anthropic model id whatever adapter will serve the run — the same defect
// shape #696 fixed for pricing. Printing that recommendation next to an
// adapter-aware stage breakdown produced output that contradicted itself:
// "provider xai" and "claude-sonnet-5" over a table of grok-4.6 rows.
//
// ok=false means the provider serves NO model in that band; the returned string
// is then the BAND, not a model id, so the caller can say so rather than name a
// model the adapter cannot dispatch. Mirrors the stamped contract: report the
// gap, never substitute another provider's answer.
func ModelForProviderBand(provider, model string) (string, bool) {
	if provider == "" || model == "" {
		return model, true
	}
	d, ok := models.Get(model)
	if !ok || len(d.Tiers) == 0 {
		// Not a registry model (a local/ollama id, say): nothing to translate,
		// and inventing a band for it would be a guess.
		return model, true
	}
	if d.Provider == provider {
		return model, true
	}
	if pm, ok := models.Resolve(provider, d.Tiers[0]); ok {
		return pm.ID, true
	}
	return d.Tiers[0], false
}

// priceCounts prices every billable pool on one rate card. Every pricing
// function here shares it, so they cannot drift into different formulas.
func priceCounts(r models.Rates, t TokenCounts) float64 {
	total := float64(t.Input)*r.Input + float64(t.Output)*r.Output
	total += float64(t.CacheRead) * rate(r.CacheRead)
	total += float64(t.CacheCreation5m) * rate(r.CacheCreation5m)
	total += float64(t.CacheCreation1h) * rate(r.CacheCreation1h)
	return total / 1_000_000
}

// rate dereferences an optional registry rate. nil means this registry entry
// carries no rate for that pool — either the provider does not bill it or the
// rate is not recorded yet (#392) — so it contributes $0 rather than a guessed
// default.
func rate(r *float64) float64 {
	if r == nil {
		return 0
	}
	return *r
}

func safePct(used, max int) float64 {
	if max <= 0 {
		return 0
	}
	return float64(used) / float64(max) * 100
}

func safePctFloat(used, max float64) float64 {
	if max <= 0 {
		return 0
	}
	return used / max * 100
}
