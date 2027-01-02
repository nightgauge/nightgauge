package orchestrator

import (
	"os"
	"slices"
	"strings"

	"github.com/nightgauge/nightgauge/internal/config"
	"github.com/nightgauge/nightgauge/internal/execution/opencodeplugin"
	"github.com/nightgauge/nightgauge/internal/intelligence/routing"
	"github.com/nightgauge/nightgauge/internal/models"
	"github.com/nightgauge/nightgauge/internal/preflight"
	"github.com/nightgauge/nightgauge/internal/state"
)

// dispatch_envelope.go resolves the effort and thinking axes of a stage
// dispatch (Issue #580 origins, grown to the wire in #581 — the spike #568
// selection-query-cutover phase this file's earlier header deferred to).
//
// Two kinds of function live here, and the distinction is the honesty rule:
//
//   - WIRE RESOLUTION (resolveWireEffort / resolveWireThinking, #581): on the
//     IPC dispatch path the scheduler is the ONLY resolver (#340), so these
//     produce the effort/thinking halves of the dispatch envelope that ride
//     `RunStageParams` next to Model. The extension executes the wire effort
//     verbatim (utils/skillRunner.ts consumes it in the modelOverride branch,
//     exactly where it consumed its own resolveStageEffort before); the wire
//     thinking is the selection query's declared answer for the dispatched
//     band under the anthropic band contract the Model field already speaks.
//     These are resolutions, not observations — the same epistemic status as
//     the Model field itself.
//   - OBSERVATION (resolveDispatchEffort / resolveDispatchThinking, #580): on
//     the Go-direct adapter path the axes stay env/adapter-owned, and these
//     return "" — absent, the #299/#397 empty-means-undetermined convention —
//     the instant Go's own evidence runs out, rather than filling the gap
//     with a plausible-looking default.

// resolveDispatchEffort returns the EFFORT_LEVELS rung the OPERATOR pinned
// for a grok-family dispatch via NIGHTGAUGE_GROK_EFFORT, or "" when the env
// var is unset/off-ladder.
//
// Since #606 the env var is an operator OVERRIDE, not the sole authority:
// internal/execution/adapters/grok.go dispatches the env value when set and
// the RunOptions-threaded envelope effort otherwise (dispatchGrokEffort).
// This observation therefore OUTRANKS the wire effort in attribution —
// mirroring the dispatch precedence — and the wire value answers when it is
// absent. Every other Go-direct adapter's effort is env/TS-owned with no
// Go-visible signal — recording a value there would be a guess, not a fact,
// so the field stays absent rather than falling back to the model's registry
// effort_default, which is only a fact about the UNOVERRIDDEN case and Go
// cannot tell whether an override happened. (On the IPC path this
// observation is superseded by the WIRE RESOLUTION above: there Go OWNS the
// effort chain, so the wire value is the fact — see the header.)
//
// The raw env value is validated against models.EffortOrder (the ladder
// pinned to the SDK's EFFORT_LEVELS authority, #394/#578): the Grok CLI
// accepts extra native rungs ("none", "minimal") that are not Nightgauge's
// vocabulary (grok_effort.go), and per the spike's vocabulary-unification
// rule the adapter-boundary translation is a one-way filter INTO
// EFFORT_LEVELS — it must never be re-widened on the way back into the run
// record.
func resolveDispatchEffort(adapterName string) string {
	if models.ProviderForAdapter(adapterName) != "xai" {
		return ""
	}
	effort := strings.TrimSpace(os.Getenv("NIGHTGAUGE_GROK_EFFORT"))
	for _, lvl := range models.EffortOrder {
		if effort == lvl {
			return effort
		}
	}
	return ""
}

// resolveDispatchThinking returns the "on"/"off" thinking state actually in
// force for a stage's dispatch, or "" when Go does not know.
//
// The base fact is the resolved model's registry data
// (behavior.thinking_default) — declared for both the anthropic and xai
// model families today, undeclared (and so absent here) for openai, google
// and copilot. The one override Go's own process can observe is the Claude
// Code disable escape hatch (CLAUDE_CODE_DISABLE_THINKING, #76's interlock,
// preflight.ThinkingDisabledInEnv): when it is set for an anthropic-provider
// stage, thinking is genuinely off regardless of the registry default. It is
// gated on the anthropic provider because the env var only affects the
// claude CLI — applying it universally would misattribute "off" to an
// adapter the flag never touched.
func resolveDispatchThinking(adapterName, model string) string {
	// ProviderFor, not ProviderForAdapter: opencode's adapter name names no
	// fixed provider (#1643), so the thinking-default lookup below must read
	// the DISPATCHED model's provider, not "other". Every other adapter's
	// answer is unchanged — ProviderFor is ProviderForAdapter's for
	// everything but opencode.
	provider := models.ProviderFor(adapterName, model)
	desc, ok := models.Resolve(provider, model)
	if !ok || desc.Behavior == nil || !state.IsThinkingState(desc.Behavior.ThinkingDefault) {
		return ""
	}
	if provider == "anthropic" && preflight.ThinkingDisabledInEnv() {
		return "off"
	}
	return desc.Behavior.ThinkingDefault
}

// resolveResumeSessionID answers RunOptions.ResumeSessionID for a stage about
// to dispatch (#1643 AC 5): the OpenCode session id recorded for this stage's
// PRIOR attempt, but only when adapter, model AND worktree all still match
// that attempt. Any of the three changing — a cap-hop, a tier descent, a
// worktree switch — answers "", starting a fresh session, because a session
// recorded under a different adapter, model or worktree names a run OpenCode
// itself has no continuity story for.
//
// Only opencode ever has a recorded session (RecordStageOpenCodeSession is
// only ever called after an opencode dispatch), so this returns "" for every
// other adapter without consulting runtime at all.
//
// lineageAllowed is ResumeAllowed for this dispatch (#55): false refuses the
// resume on an account, repo, issue, run or provider change. attempted reports
// that a recorded session was looked at; accepted that it is being resumed.
func resolveResumeSessionID(runtime *state.RuntimeState, stage state.PipelineStage, adapterName, model, worktreeDir string, lineageAllowed bool) (sessionID string, attempted, accepted bool) {
	if runtime == nil || adapterName != "opencode" {
		return "", false, false
	}
	sessionID = runtime.StageOpenCodeSession(stage)
	if sessionID == "" {
		return "", false, false
	}
	switch {
	case !lineageAllowed,
		runtime.StageAdapter(stage) != adapterName,
		runtime.StageModel(stage) != model,
		worktreeDir != "" && runtime.WorktreeDir != "" && runtime.WorktreeDir != worktreeDir:
		return "", true, false
	}
	return sessionID, true, true
}

// latestOpenCodeSessionID reads back the OpenCode session id session.js's
// plugin recorded for this dispatch's run (#1624's events file,
// opencodeplugin.EventsPath/ReadRunEvents), and returns the last non-empty
// one observed. "" when the file is disabled (EventsPath's ok=false), absent,
// unreadable, or carries no session id — every case is honest silence, never
// a guess, matching this file's #580/#606 observation convention.
func latestOpenCodeSessionID(outputFile, runID string) string {
	path, ok := opencodeplugin.EventsPath(outputFile, runID)
	if !ok {
		return ""
	}
	events, err := opencodeplugin.ReadRunEvents(path)
	if err != nil {
		return ""
	}
	sessionID := ""
	for _, ev := range events {
		if ev.SessionID != "" {
			sessionID = ev.SessionID
		}
	}
	return sessionID
}

// defaultStageEfforts is the built-in per-stage effort (#2512), consulted in
// EVERY routing mode when nothing more explicit named an effort, so an opus
// stage never leaves effort to the API default. Mirrors DEFAULT_STAGE_EFFORTS
// (stageResolver.ts). The haiku stages carry no entry: their effort is the
// model's own default. feature-dev's entry is a base that complexity raises
// (stageDefaultEffort).
var defaultStageEfforts = map[state.PipelineStage]string{
	state.StageFeaturePlanning: "medium",
	state.StageFeatureDev:      "low",
	state.StageFeatureValidate: "low",
	state.StagePRMerge:         "medium",
}

// stageDefaultEffort returns defaultStageEfforts[stage], raising feature-dev
// by the run's complexity score when model_routing.effort_auto is on — the
// same buckets as AutoModelSelector.deriveEffort (XS/S → low, M → medium,
// L/XL → high) over the routing scale (XS 1, S 2, M 3, L 5, XL 8). A zero
// score means no complexity is known and leaves the base.
func stageDefaultEffort(cfg *config.Config, stage state.PipelineStage, complexityScore int) string {
	effort := defaultStageEfforts[stage]
	if stage != state.StageFeatureDev || !resolveEffortAuto(cfg) {
		return effort
	}
	switch {
	case complexityScore >= 5:
		return "high"
	case complexityScore >= 3:
		return "medium"
	}
	return effort
}

// resolveEffortAuto resolves model_routing.effort_auto: the
// NIGHTGAUGE_MODEL_ROUTING_EFFORT_AUTO env var wins over config, and absence
// means config.DefaultEffortAuto. Same parse vocabulary as
// useEvalRecommendations.
func resolveEffortAuto(cfg *config.Config) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("NIGHTGAUGE_MODEL_ROUTING_EFFORT_AUTO"))) {
	case "true", "1", "yes":
		return true
	case "false", "0", "no":
		return false
	}
	if cfg == nil {
		return config.DefaultEffortAuto
	}
	return cfg.ModelRouting.ResolveEffortAuto()
}

// validEffortLevel keeps operator effort input to the EFFORT_LEVELS
// vocabulary, mirroring the VALID_CLAUDE_EFFORTS guards in
// getExplicitStageEffort / getModelDefaultEffort: anything else is ignored
// rather than dispatched.
func validEffortLevel(effort string) string {
	if routing.IsEffortLevel(effort) {
		return effort
	}
	return ""
}

// stageEffortConfig resolves the explicit effort chain below the mode pin,
// mirroring getStageEffort (stageResolver.ts) for the dispatch path. The IPC
// path carries no issue metadata, so feature-dev's effort_auto raise reads the
// run's routing complexity score instead:
//
//  1. NIGHTGAUGE_PIPELINE_STAGE_EFFORT_{STAGE}   env override
//  2. model_routing.stage_efforts.{stage}         config
//  3. NIGHTGAUGE_MODEL_ROUTING_DEFAULT_EFFORT     env override
//  4. model_routing.default_effort                config
//  5. defaultStageEfforts (every mode)            built-in table
//  6. "" (haiku stages — the model's declared default applies)
func stageEffortConfig(workspaceRoot string, stage state.PipelineStage, complexityScore int) string {
	cfg, err := config.Load(workspaceRoot)
	if err != nil {
		cfg = nil
	}
	if v := explicitStageEffort(cfg, stage); v != "" {
		return v
	}
	if v, _ := config.ResolveDefaultEffort(cfg, os.Getenv); v != "" {
		return v
	}
	return stageDefaultEffort(cfg, stage, complexityScore)
}

// explicitStageEffort is the effort the operator set for this one stage,
// steps 1 and 2 of stageEffortConfig's chain, or "".
func explicitStageEffort(cfg *config.Config, stage state.PipelineStage) string {
	envKey := "NIGHTGAUGE_PIPELINE_STAGE_EFFORT_" +
		strings.ToUpper(strings.ReplaceAll(string(stage), "-", "_"))
	if v := validEffortLevel(strings.TrimSpace(os.Getenv(envKey))); v != "" {
		return v
	}
	if cfg != nil && cfg.ModelRouting != nil {
		return validEffortLevel(strings.TrimSpace(cfg.ModelRouting.StageEfforts[string(stage)]))
	}
	return ""
}

// resolveWireEffort resolves the effort half of the wire envelope (#581 —
// "the wire grows effort and thinking alongside model", spike #568 §4.1).
// Mirrors resolveStageEffort (utils/skillRunner.ts) step for step, which is
// what the extension ran for itself on the IPC path before the wire carried
// the value — so the cutover is outcome-identical by construction:
//
//	Step 0  performance-mode effort pin — only `maximum` pins ({opus, high}
//	        per stage); suppressed by a NIGHTGAUGE_PIPELINE_STAGE_MODEL_*
//	        override exactly as the TS chain suppresses its Step 0.
//	Step 1  the explicit chain (stageEffortConfig), clamped into the mode's
//	        [EffortFloor, EffortCeiling] — Efficiency caps at medium, Maximum
//	        floors at high even when its model pin was overridden away.
//
// "" means no effort resolved anywhere (a stage with no built-in default): the
// extension omits `--effort` and the model's declared default rules.
// complexityScore is the run's routing complexity (0 when unknown); it only
// raises feature-dev's built-in default.
func resolveWireEffort(workspaceRoot string, stage state.PipelineStage, complexityScore int) string {
	mode := routing.ResolvePerformanceMode(workspaceRoot)
	if mode != routing.ModeElevated && stageEnvModel(stage) == "" {
		if pin := routing.ModeStageEffort(mode, string(stage)); pin != "" {
			return pin
		}
	}
	return routing.ClampEffortToEnvelope(stageEffortConfig(workspaceRoot, stage, complexityScore), routing.Envelope(mode))
}

// resolveClaudeEffort resolves the `--effort` of a stage Go starts on the
// claude CLI itself (#4569): the chain the extension is sent on the wire, then
// the rules the extension applies before it spawns the same CLI
// (utils/skillRunner.ts), so one issue runs at one effort however it was
// started. Without a value the CLI takes the user's own Claude Code setting.
//
//   - A model that declares no effort levels, or that the registry does not
//     know, gets "": the flag is omitted.
//   - The built-in defaults are calibrated for Sonnet and Opus, so Fable takes
//     its declared default, high, unless the operator set a higher effort for
//     this stage (conformEffortForFable, utils/resolvers/stageResolver.ts).
func resolveClaudeEffort(workspaceRoot string, stage state.PipelineStage, complexityScore int, model string) string {
	provider := models.ProviderForAdapter("claude")
	band := routing.TierBand(model)
	desc, ok := models.Resolve(provider, model)
	if !ok {
		desc, ok = models.Resolve(provider, band)
	}
	if !ok || len(desc.SupportedEfforts) == 0 {
		return ""
	}
	if band != "fable" {
		return resolveWireEffort(workspaceRoot, stage, complexityScore)
	}
	cfg, err := config.Load(workspaceRoot)
	if err != nil {
		cfg = nil
	}
	if v := explicitStageEffort(cfg, stage); slices.Index(models.EffortOrder, v) > slices.Index(models.EffortOrder, "high") {
		return v
	}
	return "high"
}

// resolveWireThinking resolves the thinking half of the wire envelope (#581)
// through the selection query: the dispatched band's rung under the anthropic
// provider — the band contract RunStageParams.Model already speaks (the
// extension translates the band at the last mile for codex/gemini/copilot,
// and the envelope translates or drops with it) — overridden by the mode
// envelope's thinking policy when the mode declares one (#606, spike #568
// §4.1.3; no mode does today, so the policy branch is dormant by
// construction), and adjusted by the one override Go's own process observes,
// the Claude Code disable escape hatch (#76's interlock) — an operator
// escape hatch outranks both the rung's declared default and a mode table.
// "" for a model with no rung (a user-defined local model) or an undeclared
// thinking default under a policy-less mode: absent, never fabricated.
func resolveWireThinking(model string, mode routing.PerformanceMode) string {
	return wireThinkingUnderPolicy(model, routing.Envelope(mode).ThinkingPolicy)
}

// wireThinkingUnderPolicy is resolveWireThinking with the mode's thinking
// policy made explicit — the seam the policy-branch tests exercise, since no
// shipped mode table declares a policy value yet (#606).
func wireThinkingUnderPolicy(model, policy string) string {
	thinking := ""
	if rung, ok := routing.ResolveBandEnvelope("anthropic", routing.TierBand(model), ""); ok && state.IsThinkingState(rung.Thinking) {
		thinking = rung.Thinking
	}
	if state.IsThinkingState(policy) {
		thinking = policy
	}
	if thinking == "" {
		return ""
	}
	if preflight.ThinkingDisabledInEnv() {
		return "off"
	}
	return thinking
}

// StageEnvelopeAttribution returns the thinking state and model-selection
// mode to attribute to a stage, for callers OUTSIDE this package (#888).
//
// It exists because the two dispatch paths had drifted: the scheduler
// recorded the whole #580 envelope, while the IPC notify handler — the path
// the VSCode extension uses, which is to say the path that runs — recorded
// only StageModel and StageAdapter. Every other envelope field was null on
// every successful extension run, so the calibration corpus learned nothing
// from the runs that worked.
//
// This is deliberately a thin wrapper over the SAME unexported resolvers the
// scheduler calls, not a second derivation. A copy would drift again, and the
// point of #888 is that it already had.
//
// Both values are best-effort in the way their resolvers document: thinking
// is "" when the model declares no registry default, and the mode always
// resolves (modelRoutingMode is total). Effort is deliberately NOT returned —
// see resolveDispatchEffort: Go has first-party evidence of effort only for
// the grok-family adapters, and guessing it here would put a registry default
// into a field whose contract is "observed or absent".
func StageEnvelopeAttribution(adapterName, model, workspaceRoot string) (thinking, selectionMode string) {
	return resolveDispatchThinking(adapterName, model), resolveDispatchSelectionMode(workspaceRoot)
}

// resolveDispatchSelectionMode returns model_routing.mode (manual | automatic
// | hybrid) active for this dispatch (Issue #580, resolves #462).
// modelRoutingMode is total — it never errors and defaults to "automatic" —
// so unlike its siblings above this is a genuine attribution Go always has,
// not a best-effort one; a config.Load failure here degrades to the same
// "automatic" default modelRoutingMode already returns for a nil config.
func resolveDispatchSelectionMode(workspaceRoot string) string {
	cfg, _ := config.Load(workspaceRoot)
	return modelRoutingMode(cfg)
}
