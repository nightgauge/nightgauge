package models

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"testing"
)

func canonicalRegistryBytes(t *testing.T) []byte {
	t.Helper()
	canonicalPath := filepath.Join(
		"..", "..", "packages", "nightgauge-sdk", "src", "eval", "model-registry.json",
	)
	b, err := os.ReadFile(canonicalPath)
	if err != nil {
		t.Fatalf("reading canonical SDK registry: %v", err)
	}
	return b
}

// TestParityWithCanonicalSDKRegistry is the cross-language guard: the Go mirror
// (internal/models/model-registry.json) must carry the same data as the
// canonical SDK source of truth.
//
// Comparison is on the RAW parsed JSON (map[string]any), not on the Go structs.
// That distinction is the whole point. Unmarshalling both sides into
// registryFile silently drops any key the Go structs do not model, so both
// sides lose it identically and compare equal — a field present in the
// canonical file and absent from the mirror passed as "in sync". Verified: with
// the struct comparison, adding `behavior.propensity` to the canonical file
// only, and not to the mirror, still passed. Parsing into `any` keeps every
// key, so drift in a field Go has never heard of now fails here.
//
// Parsing (rather than comparing bytes) still keeps this immune to formatting:
// whitespace, key order, and number spelling all normalize away.
//
// If this fails: run scripts/sync-model-registry.sh after editing the canonical
// file (packages/nightgauge-sdk/src/eval/model-registry.json).
func TestParityWithCanonicalSDKRegistry(t *testing.T) {
	var canonical, mirror any
	if err := json.Unmarshal(canonicalRegistryBytes(t), &canonical); err != nil {
		t.Fatalf("parsing canonical registry: %v", err)
	}
	if err := json.Unmarshal(RawJSON(), &mirror); err != nil {
		t.Fatalf("parsing embedded mirror: %v", err)
	}

	if !reflect.DeepEqual(canonical, mirror) {
		t.Errorf("Go registry mirror has drifted from the canonical SDK registry.\n" +
			"Run scripts/sync-model-registry.sh to re-sync.")
	}
}

// TestGoStructsModelEveryCanonicalField is the other half of the guard above.
// Parity proves the two FILES agree; this proves the Go TYPES can actually
// carry what the files say. A field the SDK schema adds and the Go structs omit
// is invisible to every struct-based check — the binary reads the registry and
// silently sees nothing there — so this round-trips each model through the Go
// types and fails on any key that does not survive.
//
// Round-tripping compares key paths, not values: `omitempty` legitimately drops
// zero values, but it can never drop a key the struct does not declare.
func TestGoStructsModelEveryCanonicalField(t *testing.T) {
	var raw struct {
		Models []map[string]any `json:"models"`
	}
	if err := json.Unmarshal(canonicalRegistryBytes(t), &raw); err != nil {
		t.Fatalf("parsing canonical registry: %v", err)
	}
	if len(raw.Models) == 0 {
		t.Fatal("canonical registry has no models — fixture is not in a state that can detect drift")
	}

	var typed registryFile
	if err := json.Unmarshal(canonicalRegistryBytes(t), &typed); err != nil {
		t.Fatalf("parsing canonical registry into Go types: %v", err)
	}
	if len(typed.Models) != len(raw.Models) {
		t.Fatalf("model count mismatch: raw %d, typed %d", len(raw.Models), len(typed.Models))
	}

	for i, rawModel := range raw.Models {
		reencoded, err := json.Marshal(typed.Models[i])
		if err != nil {
			t.Fatalf("re-encoding model %d: %v", i, err)
		}
		var roundTripped map[string]any
		if err := json.Unmarshal(reencoded, &roundTripped); err != nil {
			t.Fatalf("re-parsing model %d: %v", i, err)
		}
		id, _ := rawModel["id"].(string)
		assertKeysSurvive(t, id, "", rawModel, roundTripped)
	}
}

// assertKeysSurvive walks the canonical object and fails for any key missing
// from the round-tripped copy — i.e. any field the Go structs do not model.
func assertKeysSurvive(t *testing.T, modelID, path string, want, got map[string]any) {
	t.Helper()
	for key, wantVal := range want {
		where := key
		if path != "" {
			where = path + "." + key
		}
		gotVal, ok := got[key]
		if !ok {
			t.Errorf("model %q: canonical field %q is not modeled by the Go structs — "+
				"the binary parses the registry and silently loses it. "+
				"Add the field to internal/models/registry.go.", modelID, where)
			continue
		}
		wantObj, wantIsObj := wantVal.(map[string]any)
		gotObj, gotIsObj := gotVal.(map[string]any)
		if wantIsObj && gotIsObj {
			assertKeysSurvive(t, modelID, where, wantObj, gotObj)
		}
	}
}

func TestRegistryIntegrity(t *testing.T) {
	if len(All()) == 0 {
		t.Fatal("registry is empty")
	}
	for _, id := range []string{
		"claude-opus-4-8", "claude-sonnet-5", "claude-haiku-4-5-20251001", "claude-fable-5",
		"claude-fable-5-1",
	} {
		if _, ok := Get(id); !ok {
			t.Errorf("expected registry to contain %q", id)
		}
	}
	// A non-Anthropic, provider-neutral entry must exist.
	hasOther := false
	for _, m := range All() {
		if m.Provider != "anthropic" {
			hasOther = true
		}
	}
	if !hasOther {
		t.Error("expected at least one non-Anthropic provider-neutral model")
	}
}

func TestTierResolutionPrefersCurrentModel(t *testing.T) {
	got, ok := Get("sonnet")
	if !ok {
		t.Fatal("sonnet tier did not resolve")
	}
	if got.ID != "claude-sonnet-5-6" {
		t.Errorf("sonnet tier resolved to %q, want claude-sonnet-5-6 (current, not deprecated 5.5)", got.ID)
	}
	if got.Deprecated {
		t.Error("tier resolution returned a deprecated model")
	}
}

// ─── Provider-aware resolution (#56) ─────────────────────────────────────────

func TestResolveProviderTierBands(t *testing.T) {
	cases := []struct {
		provider, tier, wantID string
	}{
		{"openai", "haiku", "gpt-5.6-luna"},
		{"openai", "sonnet", "gpt-5.6-terra"},
		{"openai", "opus", "gpt-5.6-sol"},
		{"openai", "fable", "gpt-5.6-sol"},
		{"google", "haiku", "gemini-2.5-flash"},
		{"google", "sonnet", "gemini-2.5-flash"},
		{"google", "opus", "gemini-2.5-pro"},
		{"google", "fable", "gemini-2.5-pro"},
		{"copilot", "haiku", "gpt-4o-mini"},
		{"copilot", "sonnet", "gpt-4o"},
		{"copilot", "opus", "claude-sonnet-4.5"},
		{"xai", "haiku", "grok-4.6"},
		{"xai", "sonnet", "grok-4.6"},
		{"xai", "opus", "grok-4.6"},
		{"xai", "fable", "grok-4.6"},
		{"anthropic", "sonnet", "claude-sonnet-5-6"},
		{"anthropic", "opus", "claude-opus-5-6"},
		// Fable 5.2 is the band leader; 5.1 and 5 are deprecated behind it.
		// Removing the `deprecated` flag from claude-fable-5-1 makes the
		// one-leader-per-band check in TestBandUniquenessAcrossProviders fail.
		{"anthropic", "fable", "claude-fable-5-2"},
		{"anthropic", "haiku", "claude-haiku-5-5"},
	}
	for _, c := range cases {
		got, ok := Resolve(c.provider, c.tier)
		if !ok {
			t.Errorf("Resolve(%s, %s) missed, want %s", c.provider, c.tier, c.wantID)
			continue
		}
		if got.ID != c.wantID {
			t.Errorf("Resolve(%s, %s) = %s, want %s", c.provider, c.tier, got.ID, c.wantID)
		}
	}
}

func TestResolveLocalProvidersHaveNoBands(t *testing.T) {
	// ollama/lm-studio have no registry entries by design: the configured
	// local model serves every band and costs $0 via the unknown default.
	for _, provider := range []string{"ollama", "lm-studio"} {
		for _, tier := range []string{"haiku", "sonnet", "opus", "fable"} {
			if m, ok := Resolve(provider, tier); ok {
				t.Errorf("Resolve(%s, %s) = %s, want miss (local providers have no tier hierarchy)",
					provider, tier, m.ID)
			}
		}
	}
}

func TestGetTierLookupStaysAnthropic(t *testing.T) {
	// Bare tier names are the pipeline's canonical routing currency and must
	// keep resolving to Anthropic models even now that other providers carry
	// the same band names.
	for _, tier := range []string{"haiku", "sonnet", "opus", "fable"} {
		m, ok := Get(tier)
		if !ok {
			t.Fatalf("Get(%s) missed", tier)
		}
		if m.Provider != "anthropic" {
			t.Errorf("Get(%s) = %s (provider %s), want an anthropic model", tier, m.ID, m.Provider)
		}
	}
}

func TestResolveExactIDIsProviderAgnostic(t *testing.T) {
	// Concrete ids are globally unique, so an exact-id lookup resolves no
	// matter which provider the caller asked for.
	m, ok := Resolve("anthropic", "gemini-2.5-pro")
	if !ok || m.Provider != "google" {
		t.Errorf("Resolve(anthropic, gemini-2.5-pro) = %+v ok=%v, want the google entry", m, ok)
	}
}

// providerForCases mirrors testdata/provider-for-cases.json, the table the SDK's
// modelRegistry.test.ts replays, so the two languages cannot disagree.
type providerForCases struct {
	ProviderFor []struct {
		Name     string  `json:"name"`
		Adapter  string  `json:"adapter"`
		Model    string  `json:"model"`
		Provider string  `json:"provider"`
		BareID   *string `json:"bare_id"`
	} `json:"provider_for"`
	DispatchModelFor []struct {
		Name            string `json:"name"`
		Adapter         string `json:"adapter"`
		BandOrID        string `json:"band_or_id"`
		ConfiguredModel string `json:"configured_model"`
		Model           string `json:"model"`
		Error           bool   `json:"error"`
		ErrorMessage    string `json:"error_message"`
	} `json:"dispatch_model_for"`
	IsLocalProvider map[string]bool `json:"is_local_provider"`
	IsLocalBaseURL  map[string]bool `json:"is_local_base_url"`
	IsLocalModel    []struct {
		Name      string `json:"name"`
		Adapter   string `json:"adapter"`
		Model     string `json:"model"`
		Endpoints []struct {
			ID         string `json:"id"`
			Provider   string `json:"provider"`
			BaseURL    string `json:"base_url"`
			SelfHosted *bool  `json:"self_hosted"`
		} `json:"endpoints"`
		Local bool `json:"local"`
	} `json:"is_local_model"`
}

func loadProviderForCases(t *testing.T) providerForCases {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "provider-for-cases.json"))
	if err != nil {
		t.Fatalf("reading provider-for cases: %v", err)
	}
	var c providerForCases
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatalf("parsing provider-for cases: %v", err)
	}
	if len(c.ProviderFor) == 0 || len(c.DispatchModelFor) == 0 || len(c.IsLocalProvider) == 0 {
		t.Fatal("provider-for cases parsed to an empty table; an empty table passes against anything")
	}
	return c
}

// TestProviderForOpenCode pins ADR-022 § 1: an opencode model's provider is its
// normalized key, split on the first slash, and every malformed model is
// "other" with no bare id. upstream is always the raw model, unchanged.
func TestProviderForOpenCode(t *testing.T) {
	opencodeRows := 0
	for _, tc := range loadProviderForCases(t).ProviderFor {
		t.Run(tc.Name, func(t *testing.T) {
			if got := ProviderFor(tc.Adapter, tc.Model); got != tc.Provider {
				t.Errorf("ProviderFor(%q, %q) = %q, want %q", tc.Adapter, tc.Model, got, tc.Provider)
			}
			if tc.Adapter != "opencode" {
				return
			}
			if tc.BareID == nil {
				t.Fatalf("opencode case %q declares no bare_id", tc.Name)
			}
			provider, bareID, upstream := ParseOpenCodeModel(tc.Model)
			if provider != tc.Provider || bareID != *tc.BareID || upstream != tc.Model {
				t.Errorf("ParseOpenCodeModel(%q) = (%q, %q, %q), want (%q, %q, %q)",
					tc.Model, provider, bareID, upstream, tc.Provider, *tc.BareID, tc.Model)
			}
		})
		if tc.Adapter == "opencode" {
			opencodeRows++
		}
	}
	if opencodeRows == 0 {
		t.Fatal("the table has no opencode rows")
	}
}

// TestDispatchModelForOpenCode pins the band translation for opencode's -m: a
// hosted configured provider resolves the band to "<provider>/<registry id>",
// a local one serves every band with the configured model, and a provider
// with no registry bands, a bare id, or no provider at all is an error. The
// result is never a band name or a bare id.
func TestDispatchModelForOpenCode(t *testing.T) {
	for _, tc := range loadProviderForCases(t).DispatchModelFor {
		t.Run(tc.Name, func(t *testing.T) {
			got, err := DispatchModelFor(tc.Adapter, tc.BandOrID, tc.ConfiguredModel)
			if tc.Error {
				if err == nil {
					t.Fatalf("DispatchModelFor(%q, %q, %q) = %q, want an error",
						tc.Adapter, tc.BandOrID, tc.ConfiguredModel, got)
				}
				if tc.ErrorMessage != "" && err.Error() != tc.ErrorMessage {
					t.Errorf("DispatchModelFor(%q, %q, %q) error =\n  %s\nwant\n  %s",
						tc.Adapter, tc.BandOrID, tc.ConfiguredModel, err, tc.ErrorMessage)
				}
				return
			}
			if err != nil || got != tc.Model {
				t.Fatalf("DispatchModelFor(%q, %q, %q) = %q, %v; want %q",
					tc.Adapter, tc.BandOrID, tc.ConfiguredModel, got, err, tc.Model)
			}
			if tc.Adapter == "opencode" {
				if _, bareID, _ := ParseOpenCodeModel(got); bareID == "" {
					t.Errorf("DispatchModelFor returned %q, which is not a <provider>/<model>", got)
				}
			}
		})
	}
}

// TestIsLocalProvider pins the one authority on which providers run on the
// operator's own servers. "other" is never local, so an unknown provider can
// never be priced as a local $0.
func TestIsLocalProvider(t *testing.T) {
	table := loadProviderForCases(t).IsLocalProvider
	for p, want := range table {
		if got := IsLocalProvider(p); got != want {
			t.Errorf("IsLocalProvider(%q) = %v, want %v", p, got, want)
		}
	}
	for _, p := range []string{"lm-studio", "ollama", "other", "copilot", "lmstudio"} {
		if _, listed := table[p]; !listed {
			t.Errorf("the is_local_provider table must list %q", p)
		}
	}
}

// TestIsLocalBaseURL pins which base URLs are a server the operator runs:
// localhost, a loopback or a private-network IP literal, never by DNS (#2128).
func TestIsLocalBaseURL(t *testing.T) {
	table := loadProviderForCases(t).IsLocalBaseURL
	if len(table) == 0 {
		t.Fatal("the is_local_base_url table is empty")
	}
	for u, want := range table {
		if got := IsLocalBaseURL(u); got != want {
			t.Errorf("IsLocalBaseURL(%q) = %v, want %v", u, got, want)
		}
	}
}

// TestIsLocalModel pins locality by declared endpoint, not provider-key brand
// (#2128): an omlx key on a declared local endpoint is local, an undeclared
// unknown key is not.
func TestIsLocalModel(t *testing.T) {
	cases := loadProviderForCases(t).IsLocalModel
	if len(cases) == 0 {
		t.Fatal("the is_local_model table is empty")
	}
	for _, tc := range cases {
		eps := make([]LocalEndpoint, 0, len(tc.Endpoints))
		for _, e := range tc.Endpoints {
			eps = append(eps, LocalEndpoint{ID: e.ID, Provider: e.Provider, BaseURL: e.BaseURL, SelfHosted: e.SelfHosted})
		}
		if got := IsLocalModel(tc.Adapter, tc.Model, eps); got != tc.Local {
			t.Errorf("%s: IsLocalModel(%s, %s) = %v, want %v", tc.Name, tc.Adapter, tc.Model, got, tc.Local)
		}
	}
}

func TestBandUniquenessAcrossProviders(t *testing.T) {
	// At most one non-deprecated model per (provider, band): tier resolution
	// must be deterministic. mustLoad panics on violations at init; this
	// asserts the shipped data directly so a drift is a readable failure.
	seen := map[string]string{}
	for _, m := range All() {
		if m.Deprecated {
			continue
		}
		for _, tier := range m.Tiers {
			key := m.Provider + "/" + tier
			if prev, dup := seen[key]; dup {
				t.Errorf("band %s served by both %s and %s", key, prev, m.ID)
			}
			seen[key] = m.ID
		}
	}
}

// TestEffortDefaultIsSupported is the registry-wide invariant tying the two
// effort fields together: a declared `effort_default` MUST be a member of that
// model's `supported_efforts`. The two are edited independently — #547 narrowed
// one set and raised the other on the same entry in a single change — and a
// default outside its own set is a value the pipeline hands the provider
// verbatim, which is precisely how #532 died (exit 1 in seconds, no work).
// Deprecated entries are included on purpose: cost replay reads them, and an
// incoherent pair there is still a data bug.
func TestEffortDefaultIsSupported(t *testing.T) {
	checked := 0
	for _, m := range All() {
		if m.Behavior == nil || m.Behavior.EffortDefault == "" {
			continue
		}
		checked++
		if !containsString(m.SupportedEfforts, m.Behavior.EffortDefault) {
			t.Errorf("%s effort_default = %q, not in supported_efforts %v",
				m.ID, m.Behavior.EffortDefault, m.SupportedEfforts)
		}
	}
	// Without this the invariant would silently pass on an empty registry or
	// after a schema rename dropped every effort_default.
	if checked == 0 {
		t.Fatal("no model declares an effort_default — this invariant asserted nothing")
	}
}

func containsString(haystack []string, needle string) bool {
	for _, s := range haystack {
		if s == needle {
			return true
		}
	}
	return false
}

// ─── Behavior block (#77) ────────────────────────────────────────────────────

// TestActiveAnthropicModelsDeclareBehavior pins the vendor-documented facts the
// overlays reason about. These are the values an overlay reads INSTEAD of
// restating them as prose (ADR 016 §5), so a wrong one propagates silently into
// every rendered skill.
func TestActiveAnthropicModelsDeclareBehavior(t *testing.T) {
	cases := []struct {
		id              string
		thinkingOn      bool
		disableCeiling  string
		effortDefault   string
		maxOutputTokens int
	}{
		{"claude-opus-5-6", true, ThinkingDisableNever, "medium", 128000},
		{"claude-opus-5-5", true, ThinkingDisableNever, "low", 128000},
		{"claude-sonnet-5-6", true, ThinkingDisableNever, "medium", 128000},
		{"claude-opus-5", true, "high", "high", 128000},
		{"claude-sonnet-5", true, "", "high", 128000},
		{"claude-fable-5-2", true, ThinkingDisableNever, "high", 128000},
		{"claude-fable-5-1", true, ThinkingDisableNever, "high", 128000},
		{"claude-fable-5", true, ThinkingDisableNever, "high", 128000},
		{"claude-haiku-5-5", true, "high", "medium", 128000},
		{"claude-haiku-4-5-20251001", false, "", "", 64000},
	}
	for _, c := range cases {
		m, ok := Get(c.id)
		if !ok {
			t.Errorf("%s missing from registry", c.id)
			continue
		}
		if m.Behavior == nil {
			t.Errorf("%s declares no behavior block", c.id)
			continue
		}
		if got := m.ThinkingOnByDefault(); got != c.thinkingOn {
			t.Errorf("%s ThinkingOnByDefault() = %v, want %v", c.id, got, c.thinkingOn)
		}
		if got := m.Behavior.ThinkingDisableMaxEffort; got != c.disableCeiling {
			t.Errorf("%s thinking_disable_max_effort = %q, want %q", c.id, got, c.disableCeiling)
		}
		if got := m.EffortDefault(); got != c.effortDefault {
			t.Errorf("%s EffortDefault() = %q, want %q", c.id, got, c.effortDefault)
		}
		if got := m.MaxOutputTokens(); got != c.maxOutputTokens {
			t.Errorf("%s MaxOutputTokens() = %d, want %d", c.id, got, c.maxOutputTokens)
		}
	}
}

// TestActiveXaiModelsDeclareEfforts pins the per-model effort axis for every
// xAI entry against the live Grok Build CLI catalog (#547). Same contract as
// the Anthropic case above: an overlay reads these instead of restating them
// (ADR 016 §5), and a wrong level is sent verbatim to the provider.
//
// grok-build-0.1 carries the EMPTY set because that is the VENDOR FACT:
// upstream scopes `reasoning_effort` to grok-4.6 and grok-4.5 only, and
// grok-build-0.1 has no effort axis at all. `[]` is the positive "no effort
// axis" declaration, not missing data (#336).
//
// Note what this comment deliberately does NOT say. supported_efforts is a
// CAPABILITY field; whether a model is reachable is a separate axis carried by
// `tiers` and `deprecated`. #532's root cause was exactly that conflation — a
// reachability fact (which model the CLI spawns) read off the API catalog — so
// justifying an effort set by "it is unreachable anyway" would re-commit the
// same category error one level over. grok-build-0.1's unreachability is
// enforced by its missing `tiers` and its `deprecated` flag; it is not encoded
// here, and stripping either of those must break a routing test, not this one.
func TestActiveXaiModelsDeclareEfforts(t *testing.T) {
	cases := []struct {
		id            string
		efforts       []string
		effortDefault string
	}{
		{"grok-4.6", []string{"low", "medium", "high", "xhigh"}, "high"},
		{"grok-4.5", []string{"low", "medium", "high"}, "high"},
		{"grok-build-0.1", []string{}, ""},
	}
	for _, c := range cases {
		m, ok := Get(c.id)
		if !ok {
			t.Errorf("%s missing from registry", c.id)
			continue
		}
		if m.Provider != "xai" {
			t.Errorf("%s provider = %q, want xai", c.id, m.Provider)
		}
		if len(m.SupportedEfforts) != len(c.efforts) {
			t.Errorf("%s supported_efforts = %v, want %v", c.id, m.SupportedEfforts, c.efforts)
			continue
		}
		// A length check alone cannot see the distinction this test claims to
		// pin: `"supported_efforts": []` and a MISSING key both have len 0.
		// Only the nil-ness separates them — encoding/json leaves the field nil
		// when the key is absent and allocates an empty slice when it is `[]`.
		// The empty set is a positive vendor declaration (#336), so deleting the
		// key must fail here rather than read as agreement.
		if len(c.efforts) == 0 && m.SupportedEfforts == nil {
			t.Errorf("%s supported_efforts is nil (key absent), want an explicit empty []", c.id)
		}
		for i, want := range c.efforts {
			if m.SupportedEfforts[i] != want {
				t.Errorf("%s supported_efforts = %v, want %v", c.id, m.SupportedEfforts, c.efforts)
				break
			}
		}
		if got := m.EffortDefault(); got != c.effortDefault {
			t.Errorf("%s effort_default = %q, want %q", c.id, got, c.effortDefault)
		}
	}
}

// TestFableRejectsDisabledThinkingAtEveryEffort is the case the pre-#77 schema
// could not express. Fable 5 returns a 400 for disabled thinking at ANY effort,
// but the only way to say that was to omit the field — which means the exact
// opposite (unconstrained), so the interlock waved the config through.
//
// The assertion is on the conflict decision at EVERY rung of the ladder, not
// just the top: an off-by-one that only guarded xhigh/max (the Opus 5 shape)
// would still pass a `low` + thinking-disabled config straight into the 400.
func TestFableRejectsDisabledThinkingAtEveryEffort(t *testing.T) {
	m, ok := Get("claude-fable-5")
	if !ok {
		t.Fatal("claude-fable-5 missing from registry")
	}
	if m.Behavior == nil || m.Behavior.ThinkingDisableMaxEffort != ThinkingDisableNever {
		t.Fatalf("fixture is not in the state the bug requires: fable must declare %q, got %+v",
			ThinkingDisableNever, m.Behavior)
	}
	for _, effort := range EffortOrder {
		conflict, maxAllowed := m.ThinkingDisableConflict(effort)
		if !conflict {
			t.Errorf("ThinkingDisableConflict(%q) = false; fable rejects disabled thinking "+
				"at every effort, so this config reaches the provider and 400s", effort)
		}
		if maxAllowed != ThinkingDisableNever {
			t.Errorf("ThinkingDisableConflict(%q) ceiling = %q, want %q — rendering an effort "+
				"level here tells the operator to lower effort, which cannot fix it",
				effort, maxAllowed, ThinkingDisableNever)
		}
	}
}

// TestOpus5CeilingStillBoundedAtHigh guards the other direction: adding the
// "never" branch must not turn Opus 5's `high` ceiling into a blanket refusal.
func TestOpus5CeilingStillBoundedAtHigh(t *testing.T) {
	m, ok := Get("claude-opus-5")
	if !ok {
		t.Fatal("claude-opus-5 missing from registry")
	}
	allowed := map[string]bool{"low": false, "medium": false, "high": false, "xhigh": true, "max": true}
	for effort, wantConflict := range allowed {
		conflict, _ := m.ThinkingDisableConflict(effort)
		if conflict != wantConflict {
			t.Errorf("opus-5 ThinkingDisableConflict(%q) = %v, want %v", effort, conflict, wantConflict)
		}
	}
}

// TestPropensityAccessorsReadRegistryData asserts the accessors return what the
// registry declares — and that the opus-4-8 → opus-5 DELEGATION INVERSION is
// visible in data. That inversion is the reason the axis exists: 4.8
// under-reaches for subagents and 5 over-reaches, so one static skill cannot
// serve both, and an overlay keyed on the wrong direction is worse than none.
func TestPropensityAccessorsReadRegistryData(t *testing.T) {
	opus5, ok := Get("claude-opus-5")
	if !ok {
		t.Fatal("claude-opus-5 missing from registry")
	}
	opus48, ok := Get("claude-opus-4-8")
	if !ok {
		t.Fatal("claude-opus-4-8 missing from registry")
	}

	if got := opus5.VerificationPropensity(); got != PropensityHigh {
		t.Errorf("opus-5 VerificationPropensity() = %q, want %q", got, PropensityHigh)
	}
	if got := opus5.DelegationPropensity(); got != PropensityHigh {
		t.Errorf("opus-5 DelegationPropensity() = %q, want %q", got, PropensityHigh)
	}
	if got := opus5.NarrationPropensity(); got != PropensityHigh {
		t.Errorf("opus-5 NarrationPropensity() = %q, want %q", got, PropensityHigh)
	}
	if got := opus48.DelegationPropensity(); got != PropensityLow {
		t.Errorf("opus-4-8 DelegationPropensity() = %q, want %q", got, PropensityLow)
	}
	if opus5.DelegationPropensity() == opus48.DelegationPropensity() {
		t.Error("opus-5 and opus-4-8 report the same delegation propensity; the documented " +
			"inversion between them is what the axis exists to capture")
	}

	// Fable 5.1 matches opus-5 on verification and delegation but drops to LOW
	// narration: the 5.1 release notes call out fewer between-tool progress
	// updates as a behavior change from Fable 5 (#1274). An overlay keyed on
	// opus-5's `high` narration would fight a model that already narrates less.
	fable51, ok := Get("claude-fable-5-1")
	if !ok {
		t.Fatal("claude-fable-5-1 missing from registry")
	}
	if got := fable51.VerificationPropensity(); got != PropensityHigh {
		t.Errorf("fable-5-1 VerificationPropensity() = %q, want %q", got, PropensityHigh)
	}
	if got := fable51.DelegationPropensity(); got != PropensityHigh {
		t.Errorf("fable-5-1 DelegationPropensity() = %q, want %q", got, PropensityHigh)
	}
	if got := fable51.NarrationPropensity(); got != PropensityLow {
		t.Errorf("fable-5-1 NarrationPropensity() = %q, want %q", got, PropensityLow)
	}
	if fable51.NarrationPropensity() == opus5.NarrationPropensity() {
		t.Error("fable-5-1 and opus-5 report the same narration propensity; the documented " +
			"drop to fewer between-tool progress updates is what this axis records")
	}
}

// TestPropensityDefaultsToNormal is the fail-open contract. Every accessor is
// total: a model with no propensity block, a model with no behavior block at
// all, and the zero descriptor (what an unknown or local model resolves to) all
// read `normal` rather than panicking or returning "".
func TestPropensityDefaultsToNormal(t *testing.T) {
	haiku, ok := Get("claude-haiku-4-5-20251001")
	if !ok {
		t.Fatal("claude-haiku-4-5-20251001 missing from registry")
	}
	if haiku.Behavior == nil || haiku.Behavior.Propensity != nil {
		t.Fatalf("fixture is not in the state the bug requires: haiku must have a behavior "+
			"block with NO propensity, got %+v", haiku.Behavior)
	}

	sonnet, _ := Get("claude-sonnet-5")
	for _, c := range []struct {
		label string
		m     ModelDescriptor
		axis  func(ModelDescriptor) string
	}{
		{"haiku(behavior, no propensity).verification", haiku, ModelDescriptor.VerificationPropensity},
		{"haiku(behavior, no propensity).delegation", haiku, ModelDescriptor.DelegationPropensity},
		{"haiku(behavior, no propensity).narration", haiku, ModelDescriptor.NarrationPropensity},
		{"sonnet(propensity, no delegation axis).delegation", sonnet, ModelDescriptor.DelegationPropensity},
		{"zero descriptor (unknown/local model).verification", ModelDescriptor{}, ModelDescriptor.VerificationPropensity},
		{"zero descriptor (unknown/local model).delegation", ModelDescriptor{}, ModelDescriptor.DelegationPropensity},
		{"zero descriptor (unknown/local model).narration", ModelDescriptor{}, ModelDescriptor.NarrationPropensity},
	} {
		if got := c.axis(c.m); got != PropensityNormal {
			t.Errorf("%s = %q, want %q", c.label, got, PropensityNormal)
		}
	}
}

// TestUnknownModelHasNoThinkingConstraint pins the fail-open path for the
// interlock: local/unknown models have no registry entry, so nothing can
// conflict and local runs are never blocked.
func TestUnknownModelHasNoThinkingConstraint(t *testing.T) {
	var zero ModelDescriptor
	for _, effort := range EffortOrder {
		if conflict, _ := zero.ThinkingDisableConflict(effort); conflict {
			t.Errorf("zero descriptor conflicts at %q; unknown/local models must fail open", effort)
		}
	}
}

// TestAnthropicCacheRatesFollowPublishedMultipliers pins every Anthropic
// entry's cache rates to the vendor's published multipliers off base input:
// cache READ is 0.1x, a 5-minute cache WRITE is 1.25x, and a 1-hour cache
// WRITE is 2.0x. These are not independent numbers to be maintained by hand —
// they are derived, and #358 shipped a formula that bills all three pools, so
// a typo in any one of them silently mis-prices every run on that model.
//
// If a future Anthropic model genuinely deviates from the published
// multipliers, do NOT relax this test: add that id to an explicit exception
// list here carrying the vendor's published per-1M number and a link to the
// pricing page that states it. An exception must be visible and sourced; a
// loosened assertion is neither. cacheReadMultiplierOverrides below is that
// list, and it is keyed per MODEL: one deviating entry never widens the
// tolerance for the provider.
//
// Comparison note: 1.25 and 2.0 are exactly representable in binary floating
// point, so the write rates match their products bit-for-bit. 0.1 is not
// (0.1*3.0 is 0.30000000000000004, while the published Sonnet read rate is
// 0.30), so the check allows a relative epsilon rather than pretending the
// product is exact.
func TestAnthropicCacheRatesFollowPublishedMultipliers(t *testing.T) {
	const (
		cacheReadMultiplier       = 0.1
		cacheCreation5mMultiplier = 1.25
		cacheCreation1hMultiplier = 2.0
	)

	// cacheReadMultiplierOverrides is the sourced per-model exception list for
	// the READ pool. Fable 5.1 prices cached reads at $0.25/MTok against a
	// $10.00/MTok input sticker — 0.025x, a quarter of Fable 5's rate and the
	// first Anthropic entry to leave the 0.1x line. Source: "What's new in
	// Claude Fable 5.1",
	// https://platform.claude.com/docs/en/models/fable-5-1/whats-new-fable-5-1
	// (#1274). Its cache WRITE pools are unchanged and stay on the derivation.
	// Fable 5.2 keeps the multiplier: $0.20 against $8.00.
	// Opus 5.5 and 5.6 price cached reads at $0.20/MTok against a $4.00/MTok
	// input sticker, and Sonnet 5.5 and 5.6 at $0.10 against $2.00 — 0.05x,
	// half of Opus 5's line. Source: Claude pricing (footnote 2, read
	// 2026-12-21), https://platform.claude.com/docs/en/about-claude/pricing.
	// Their cache WRITE pools stay on the derivation.
	cacheReadMultiplierOverrides := map[string]float64{
		"claude-fable-5-2":  0.025,
		"claude-fable-5-1":  0.025,
		"claude-opus-5-6":   0.05,
		"claude-opus-5-5":   0.05,
		"claude-sonnet-5-6": 0.05,
		"claude-sonnet-5-5": 0.05,
	}

	seen := 0
	for _, m := range All() {
		if m.Provider != "anthropic" {
			continue
		}
		seen++
		readMultiplier := cacheReadMultiplier
		if override, ok := cacheReadMultiplierOverrides[m.ID]; ok {
			readMultiplier = override
		}
		t.Run(m.ID, func(t *testing.T) {
			for _, c := range []struct {
				pool string
				got  *float64
				want float64
			}{
				{"cache_read", m.Rates.CacheRead, m.Rates.Input * readMultiplier},
				{"cache_creation_5m", m.Rates.CacheCreation5m, m.Rates.Input * cacheCreation5mMultiplier},
				{"cache_creation_1h", m.Rates.CacheCreation1h, m.Rates.Input * cacheCreation1hMultiplier},
			} {
				if c.got == nil {
					t.Errorf("%s is nil; Anthropic bills every cache pool, so a nil "+
						"rate prices it at $0 and under-reports the bill", c.pool)
					continue
				}
				if !ratesEqual(*c.got, c.want) {
					t.Errorf("%s = %g, want %g (input %g x published multiplier)",
						c.pool, *c.got, c.want, m.Rates.Input)
				}
			}
		})
	}
	if seen == 0 {
		t.Fatal("no anthropic models in the registry; this test asserted nothing")
	}
}

// ratesEqual compares two per-1M rates. Exact first — the 1.25x/2.0x products
// are exact in binary — then a relative epsilon for the 0.1x read rate, whose
// product is not.
func ratesEqual(got, want float64) bool {
	if got == want {
		return true
	}
	return math.Abs(got-want) <= 1e-12*math.Abs(want)
}

// ---------------------------------------------------------------------------
// Cross-language pin for the effort ladder (#394).
//
// EffortOrder in registry.go says it "Mirrors EFFORT_LEVELS in the SDK", and
// until now nothing enforced that claim: the two lists were identical by hand.
// #394 made EFFORT_LEVELS the single effort vocabulary authority on the
// TypeScript side, and every TS surface now derives from it — but Go cannot
// import TypeScript, so EffortOrder is a genuine second definition. Drift here
// is not cosmetic: effortIndex returns -1 for a level Go has not heard of, so a
// ladder entry the SDK adds and Go misses is silently treated as "not an effort
// level" by every Go comparison that walks the ladder.
//
// This test reads the SDK source, extracts the EFFORT_LEVELS array literal, and
// requires EffortOrder to equal it element-for-element IN ORDER — the ladder is
// ascending reasoning depth, so a reordering is as wrong as a missing member.
// It never skips: an unreadable file, or a const that has been renamed or
// rewritten in a form this extractor cannot read, is a FAILURE, because a pin
// that quietly stops checking hides exactly the drift it exists to catch.

// tsEffortSourcePath is the SDK-side authority, relative to this package
// directory (go test runs with cwd = the package dir).
var tsEffortSourcePath = filepath.Join(
	"..", "..", "packages", "nightgauge-sdk", "src", "eval", "modelEvalSchemas.ts",
)

// tsEffortLiteralRegexp lifts `export const EFFORT_LEVELS = [...] as const;`
// out of the TypeScript source. Whitespace is elastic because prettier reflows
// the array whenever its width changes. The `(?m)^` anchor requires the
// declaration at column 0 — a module-scope `export const` always is — so a
// `//`- or ` * `-prefixed COPY inside a comment can never satisfy the pin.
//
// Capture 1 is the raw bracket contents; tsEffortMemberRegexp splits it.
var tsEffortLiteralRegexp = regexp.MustCompile(
	`(?m)^export const EFFORT_LEVELS\s*=\s*\[([^\]]*)\]\s*as const;`)

// tsEffortMemberRegexp pulls the quoted members out of the array body, in
// source order. Both quote styles are accepted because prettier's choice is a
// formatting decision, not a semantic one.
var tsEffortMemberRegexp = regexp.MustCompile(`["']([^"']+)["']`)

// effortRealignHint is appended to every failure: the fixer needs to know which
// two sites are peers and which one is the authority.
const effortRealignHint = "re-align the two definition sites: " +
	"internal/models/registry.go (EffortOrder) and " +
	"packages/nightgauge-sdk/src/eval/modelEvalSchemas.ts (EFFORT_LEVELS). " +
	"EFFORT_LEVELS is the authority (#394) — every TypeScript surface derives " +
	"from it — so Go follows it, in the same ascending-depth order."

func TestEffortOrderPinnedToSDKEffortLevels(t *testing.T) {
	source, err := os.ReadFile(tsEffortSourcePath)
	if err != nil {
		t.Fatalf("cannot read the SDK authority at %s: %v\n"+
			"This pin is path-coupled: if modelEvalSchemas.ts moved or was renamed, move "+
			"tsEffortSourcePath in this test with it — do NOT delete the pin. %s",
			tsEffortSourcePath, err, effortRealignHint)
	}

	matches := tsEffortLiteralRegexp.FindAllStringSubmatch(string(source), -1)
	switch len(matches) {
	case 1:
		// The pinned shape. Fall through to the comparison below.
	case 0:
		t.Fatalf("no `export const EFFORT_LEVELS = [...] as const;` array literal found in %s.\n"+
			"The const was renamed, deleted, or rewritten in a form this pin cannot read "+
			"(e.g. built from another array at runtime — keep the inline literal so both "+
			"languages can read the ladder from one place). The literal must be a top-level "+
			"declaration in THIS file: a commented-out copy or a re-export from another "+
			"module does not count. A missing definition is a FAILURE, never a skip. %s",
			tsEffortSourcePath, effortRealignHint)
	default:
		t.Fatalf("found %d `export const EFFORT_LEVELS = [...]` literals in %s; expected exactly 1.\n"+
			"Ambiguous: this pin cannot tell which one the SDK actually exports, and #394 "+
			"exists precisely to keep the vocabulary to a single declaration. %s",
			len(matches), tsEffortSourcePath, effortRealignHint)
	}

	var want []string
	for _, m := range tsEffortMemberRegexp.FindAllStringSubmatch(matches[0][1], -1) {
		want = append(want, m[1])
	}
	if len(want) == 0 {
		t.Fatalf("EFFORT_LEVELS in %s parsed to zero members from body %q.\n"+
			"An empty extraction would make this pin pass against anything. %s",
			tsEffortSourcePath, matches[0][1], effortRealignHint)
	}
	t.Logf("extracted EFFORT_LEVELS from %s: %q", tsEffortSourcePath, want)

	if !reflect.DeepEqual(EffortOrder, want) {
		t.Errorf("effort ladder has DRIFTED between Go and the SDK:\n"+
			"  Go   EffortOrder    = %q\n"+
			"  TS   EFFORT_LEVELS  = %q\n"+
			"(internal/models/registry.go vs %s)\n"+
			"Order matters as much as membership: the ladder is ascending reasoning depth "+
			"and effortIndex compares positions in it. %s",
			EffortOrder, want, tsEffortSourcePath, effortRealignHint)
	}
}

// TestWithSuccessors: an excluded id covers the models that replaced it, and
// never an older or unrelated one.
func TestWithSuccessors(t *testing.T) {
	leader, ok := Get("fable")
	if !ok {
		t.Fatal("no live fable model")
	}
	got := WithSuccessors([]string{"claude-fable-5", "gpt-5.5"})
	if !slices.Contains(got, "claude-fable-5") || !slices.Contains(got, leader.ID) || !slices.Contains(got, "gpt-5.5") {
		t.Errorf("WithSuccessors = %v, want the id, the live leader %s and gpt-5.5", got, leader.ID)
	}
	if got := WithSuccessors([]string{leader.ID}); len(got) != 1 {
		t.Errorf("WithSuccessors(%s) = %v, want only itself", leader.ID, got)
	}
	if got := WithSuccessors([]string{"not-a-model"}); len(got) != 1 {
		t.Errorf("WithSuccessors(unknown) = %v, want it unchanged", got)
	}
}
