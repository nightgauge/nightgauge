package orchestrator

import (
	"testing"

	"github.com/nightgauge/nightgauge/internal/intelligence/routing"
	"github.com/nightgauge/nightgauge/internal/state"
)

// TestResolveDispatchEffort pins the honest, narrow evidence
// resolveDispatchEffort has: the grok-family adapters' NIGHTGAUGE_GROK_EFFORT
// dispatch env var, validated against the canonical EFFORT_LEVELS ladder, and
// absolutely nothing else (Issue #580).
//
// Serial: sets the environment.
func TestResolveDispatchEffort(t *testing.T) {
	tests := []struct {
		name      string
		adapter   string
		envEffort string
		want      string
	}{
		{"grok, unset env, no evidence", "grok", "", ""},
		{"grok, valid low rung", "grok", "low", "low"},
		{"grok, valid high rung", "grok", "high", "high"},
		{"grok, valid top rung", "grok", "max", "max"},
		{
			"grok, grok-native extra rung not in EFFORT_LEVELS",
			"grok", "minimal", "",
		},
		{"grok, another grok-native extra rung", "grok", "none", ""},
		{"grok, garbage value", "grok", "extreme", ""},
		{"grok-headless prefix also counts as xai", "grok-headless", "high", "high"},
		{"claude adapter never reads the grok env var", "claude", "high", ""},
		{"codex adapter never reads the grok env var", "codex", "high", ""},
		{"empty adapter has no provider evidence", "", "high", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("NIGHTGAUGE_GROK_EFFORT", tc.envEffort)
			if got := resolveDispatchEffort(tc.adapter); got != tc.want {
				t.Errorf("resolveDispatchEffort(%q) with NIGHTGAUGE_GROK_EFFORT=%q = %q, want %q",
					tc.adapter, tc.envEffort, got, tc.want)
			}
		})
	}
}

// TestResolveDispatchThinking pins the registry-derived thinking axis and the
// anthropic-only interlock override (Issue #580).
//
// Serial: sets the environment.
func TestResolveDispatchThinking(t *testing.T) {
	tests := []struct {
		name            string
		adapter         string
		model           string
		disableThinking string
		want            string
	}{
		{"claude sonnet band defaults on", "claude", "sonnet", "", "on"},
		{"claude haiku band defaults on", "claude", "haiku", "", "on"},
		{"claude haiku 4.5 defaults off", "claude", "claude-haiku-4-5-20251001", "", "off"},
		{
			"claude sonnet with the disable escape hatch set",
			"claude", "sonnet", "1", "off",
		},
		{
			"claude haiku with the disable escape hatch set",
			"claude", "haiku", "true", "off",
		},
		{
			"grok defaults on and the claude escape hatch does not touch it",
			"grok", "grok-4.6", "1", "on",
		},
		{"codex model declares no thinking_default", "codex", "gpt-5.6-sol", "", ""},
		{"unresolvable model", "claude", "not-a-real-model-xyz", "", ""},
		{"empty model", "claude", "", "", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.disableThinking != "" {
				t.Setenv("CLAUDE_CODE_DISABLE_THINKING", tc.disableThinking)
			}
			if got := resolveDispatchThinking(tc.adapter, tc.model); got != tc.want {
				t.Errorf("resolveDispatchThinking(%q, %q) = %q, want %q",
					tc.adapter, tc.model, got, tc.want)
			}
		})
	}
}

// TestResolveDispatchSelectionMode pins that the mode this issue records is
// the SAME value dispatch_routing.go's modelRoutingMode already resolves for
// model selection itself (Issue #580, resolves #462) — not a second,
// independently-drifting notion of "mode".
//
// Serial: sets the environment.
func TestResolveDispatchSelectionMode(t *testing.T) {
	t.Run("no config: automatic default", func(t *testing.T) {
		dir := isolatedWorkspace(t)
		if got := resolveDispatchSelectionMode(dir); got != "automatic" {
			t.Errorf("resolveDispatchSelectionMode = %q, want %q", got, "automatic")
		}
	})

	t.Run("model_routing.mode: manual in config", func(t *testing.T) {
		dir := routedWorkspace(t, "model_routing:\n  mode: manual\n")
		if got := resolveDispatchSelectionMode(dir); got != "manual" {
			t.Errorf("resolveDispatchSelectionMode = %q, want %q", got, "manual")
		}
	})

	t.Run("model_routing.mode: hybrid in config", func(t *testing.T) {
		dir := routedWorkspace(t, "model_routing:\n  mode: hybrid\n")
		if got := resolveDispatchSelectionMode(dir); got != "hybrid" {
			t.Errorf("resolveDispatchSelectionMode = %q, want %q", got, "hybrid")
		}
	})

	t.Run("env override wins over config, matching modelRoutingMode", func(t *testing.T) {
		dir := routedWorkspace(t, "model_routing:\n  mode: manual\n")
		t.Setenv("NIGHTGAUGE_MODEL_ROUTING_MODE", "hybrid")
		if got := resolveDispatchSelectionMode(dir); got != "hybrid" {
			t.Errorf("resolveDispatchSelectionMode = %q, want %q — the env override must win", got, "hybrid")
		}
	})
}

// isolateEffortEnv clears the ambient effort inputs the wire chain reads, so
// a developer's exported overrides never leak into an assertion.
func isolateEffortEnv(t *testing.T) {
	t.Helper()
	t.Setenv("NIGHTGAUGE_PIPELINE_STAGE_EFFORT_FEATURE_DEV", "")
	t.Setenv("NIGHTGAUGE_MODEL_ROUTING_DEFAULT_EFFORT", "")
	t.Setenv("NIGHTGAUGE_PIPELINE_STAGE_MODEL_FEATURE_DEV", "")
	t.Setenv("NIGHTGAUGE_MODEL_ROUTING_EFFORT_AUTO", "")
}

// TestResolveWireEffort pins the Go mirror of the TS resolveStageEffort chain
// (#581): the wire effort must be exactly what the extension resolved for
// itself on the IPC path before the wire carried the value — that identity is
// the whole behavioral-compatibility argument for flipping effort precedence
// to the wire. TS twin: resolveModel.modeKnobAgreement.test.ts (mode knobs)
// and the resolveStageEffort suite.
//
// Serial: sets the environment.
func TestResolveWireEffort(t *testing.T) {
	stage := state.StageFeatureDev

	t.Run("elevated, no config: the built-in low feature-dev base", func(t *testing.T) {
		dir := isolatedWorkspace(t)
		isolateEffortEnv(t)
		if got := resolveWireEffort(dir, stage, 0); got != "low" {
			t.Errorf("resolveWireEffort = %q, want \"low\"", got)
		}
	})

	t.Run("maximum pins {opus, high} per stage", func(t *testing.T) {
		dir := isolatedWorkspace(t)
		isolateEffortEnv(t)
		t.Setenv("NIGHTGAUGE_PERFORMANCE_MODE", "maximum")
		if got := resolveWireEffort(dir, stage, 0); got != "high" {
			t.Errorf("resolveWireEffort(maximum) = %q, want \"high\"", got)
		}
	})

	t.Run("maximum + stage model env override: pin suppressed, effort floor still raises", func(t *testing.T) {
		// Mirrors resolveStageEffort exactly: the NIGHTGAUGE_PIPELINE_STAGE_MODEL_*
		// override suppresses the mode's Step-0 pin, and the [effortFloor,
		// effortCeiling] clamp introduces the floor over the unresolved effort.
		dir := isolatedWorkspace(t)
		isolateEffortEnv(t)
		t.Setenv("NIGHTGAUGE_PERFORMANCE_MODE", "maximum")
		t.Setenv("NIGHTGAUGE_PIPELINE_STAGE_MODEL_FEATURE_DEV", "sonnet")
		if got := resolveWireEffort(dir, stage, 0); got != "high" {
			t.Errorf("resolveWireEffort(maximum, model env override) = %q, want \"high\"", got)
		}
	})

	t.Run("efficiency caps a configured effort at medium", func(t *testing.T) {
		dir := routedWorkspace(t, "model_routing:\n  stage_efforts:\n    feature-dev: xhigh\n")
		isolateEffortEnv(t)
		t.Setenv("NIGHTGAUGE_PERFORMANCE_MODE", "efficiency")
		if got := resolveWireEffort(dir, stage, 0); got != "medium" {
			t.Errorf("resolveWireEffort(efficiency, xhigh config) = %q, want \"medium\"", got)
		}
	})

	t.Run("env stage effort wins over config default_effort", func(t *testing.T) {
		dir := routedWorkspace(t, "model_routing:\n  default_effort: high\n")
		isolateEffortEnv(t)
		t.Setenv("NIGHTGAUGE_PIPELINE_STAGE_EFFORT_FEATURE_DEV", "low")
		if got := resolveWireEffort(dir, stage, 0); got != "low" {
			t.Errorf("resolveWireEffort(env low over config high) = %q, want \"low\"", got)
		}
	})

	t.Run("config stage_efforts, then default_effort", func(t *testing.T) {
		dir := routedWorkspace(t, "model_routing:\n  default_effort: high\n  stage_efforts:\n    feature-dev: medium\n")
		isolateEffortEnv(t)
		if got := resolveWireEffort(dir, stage, 0); got != "medium" {
			t.Errorf("resolveWireEffort(stage_efforts over default_effort) = %q, want \"medium\"", got)
		}
		dir2 := routedWorkspace(t, "model_routing:\n  default_effort: high\n")
		if got := resolveWireEffort(dir2, stage, 0); got != "high" {
			t.Errorf("resolveWireEffort(default_effort) = %q, want \"high\"", got)
		}
	})

	t.Run("manual mode uses the same DEFAULT_STAGE_EFFORTS table", func(t *testing.T) {
		dir := routedWorkspace(t, "model_routing:\n  mode: manual\n")
		isolateEffortEnv(t)
		if got := resolveWireEffort(dir, stage, 0); got != "low" {
			t.Errorf("resolveWireEffort(manual, feature-dev) = %q, want \"low\"", got)
		}
		if got := resolveWireEffort(dir, state.StagePRCreate, 0); got != "" {
			t.Errorf("resolveWireEffort(manual, pr-create) = %q, want \"\" — table has no entry", got)
		}
	})

	t.Run("off-ladder values are ignored, not dispatched", func(t *testing.T) {
		dir := routedWorkspace(t, "model_routing:\n  stage_efforts:\n    feature-dev: turbo\n")
		isolateEffortEnv(t)
		if got := resolveWireEffort(dir, stage, 0); got != "low" {
			t.Errorf("resolveWireEffort(invalid config value) = %q, want the built-in \"low\"", got)
		}
	})
}

// TestOpusStageEffortDefault pins #2120 for the opus band's holder: with no
// override, feature-dev runs at the built-in stage default, "low", not at the
// model's own effort_default ("medium" on Opus 5.6).
// When no explicit effort resolves, the wire omits the flag and the opus
// band's rung (the registry's declared default) is what the model runs at;
// an explicit stage or default effort still outranks it.
//
// Serial: sets the environment.
func TestOpusStageEffortDefault(t *testing.T) {
	stage := state.StageFeatureDev
	// effective mirrors the dispatch contract: a non-empty wire effort is
	// sent; an empty one leaves the model's declared default in force.
	effective := func(wire string) string {
		if wire != "" {
			return wire
		}
		rung, ok := routing.ResolveBandEnvelope("anthropic", routing.TierOpus, "")
		if !ok {
			t.Fatalf("no anthropic rung for the opus band")
		}
		if rung.ModelID != "claude-opus-5-6" {
			t.Fatalf("opus band resolves to %q, want claude-opus-5-6", rung.ModelID)
		}
		return rung.Effort
	}

	t.Run("no override: the built-in stage default, low", func(t *testing.T) {
		dir := isolatedWorkspace(t)
		isolateEffortEnv(t)
		if got := effective(resolveWireEffort(dir, stage, 0)); got != "low" {
			t.Errorf("effective effort = %q, want \"low\"", got)
		}
	})

	t.Run("explicit stage override: high", func(t *testing.T) {
		dir := isolatedWorkspace(t)
		isolateEffortEnv(t)
		t.Setenv("NIGHTGAUGE_PIPELINE_STAGE_EFFORT_FEATURE_DEV", "high")
		if got := effective(resolveWireEffort(dir, stage, 0)); got != "high" {
			t.Errorf("effective effort = %q, want \"high\"", got)
		}
	})

	t.Run("model_routing.default_effort: high", func(t *testing.T) {
		dir := routedWorkspace(t, "model_routing:\n  default_effort: high\n")
		isolateEffortEnv(t)
		if got := effective(resolveWireEffort(dir, stage, 0)); got != "high" {
			t.Errorf("effective effort = %q, want \"high\"", got)
		}
	})
}

// TestResolveWireThinking pins the wire thinking to the selection query's
// declared rung under the band contract the wire Model already speaks (#581),
// with the CLAUDE_CODE_DISABLE_THINKING interlock as the one override. Every
// mode passes the same table because no mode declares a thinking policy
// (#606): the policy axis exists and is consumed, but its column is empty —
// so the mode parameter must be behaviorally inert today.
//
// Serial: sets the environment.
func TestResolveWireThinking(t *testing.T) {
	tests := []struct {
		name            string
		model           string
		disableThinking string
		want            string
	}{
		{"sonnet band: declared on", "sonnet", "", "on"},
		{"haiku band: declared on", "haiku", "", "on"},
		{"concrete id collapses onto its band", "claude-sonnet-5", "", "on"},
		{"disable interlock forces off", "sonnet", "1", "off"},
		{"local model has no rung: absent", "my-local-model", "", ""},
		{"empty model: absent", "", "", ""},
	}
	modes := []routing.PerformanceMode{
		routing.ModeEfficiency, routing.ModeElevated, routing.ModeMaximum, routing.ModeFrontier,
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.disableThinking != "" {
				t.Setenv("CLAUDE_CODE_DISABLE_THINKING", tc.disableThinking)
			}
			for _, mode := range modes {
				if got := resolveWireThinking(tc.model, mode); got != tc.want {
					t.Errorf("resolveWireThinking(%q, %s) = %q, want %q", tc.model, mode, got, tc.want)
				}
			}
		})
	}
}

// TestWireThinkingUnderPolicy exercises the policy branch the wire thinking
// grew in #606 (spike #568 §4.1.3) at its explicit seam, since no shipped
// mode declares a policy value yet: a policy overrides the rung's declared
// default, supplies a value where the rung declares none, an off-vocabulary
// policy is ignored, and the disable interlock still wins over a policy.
//
// Serial: sets the environment.
func TestWireThinkingUnderPolicy(t *testing.T) {
	tests := []struct {
		name            string
		model           string
		policy          string
		disableThinking string
		want            string
	}{
		{"policy overrides the declared default", "sonnet", "off", "", "off"},
		{"policy raises where the rung declares off", "haiku", "on", "", "on"},
		{"policy supplies a value where no rung exists", "my-local-model", "on", "", "on"},
		{"off-vocabulary policy is ignored, not dispatched", "sonnet", "hard", "", "on"},
		{"disable interlock outranks the policy", "haiku", "on", "1", "off"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.disableThinking != "" {
				t.Setenv("CLAUDE_CODE_DISABLE_THINKING", tc.disableThinking)
			}
			if got := wireThinkingUnderPolicy(tc.model, tc.policy); got != tc.want {
				t.Errorf("wireThinkingUnderPolicy(%q, %q) = %q, want %q", tc.model, tc.policy, got, tc.want)
			}
		})
	}
}

// TestResolveWireEffortStageDefaults pins the built-in per-stage effort (#2512)
// in every routing mode: opus stages always send an explicit effort, the haiku
// stages send none. TS twin: modelRoutingConfig.test.ts "per-stage defaults".
//
// Serial: sets the environment (via routedWorkspace).
func TestResolveWireEffortStageDefaults(t *testing.T) {
	want := map[state.PipelineStage]string{
		state.StageIssueRefine:     "",
		state.StageIssuePickup:     "",
		state.StageFeaturePlanning: "medium",
		state.StageFeatureDev:      "low",
		state.StageFeatureValidate: "low",
		state.StagePRCreate:        "",
		state.StagePRMerge:         "medium",
	}
	for _, mode := range []string{"automatic", "hybrid", "manual"} {
		t.Run(mode, func(t *testing.T) {
			dir := routedWorkspace(t, "model_routing:\n  mode: "+mode+"\n")
			isolateEffortEnv(t)
			for stage, w := range want {
				if got := resolveWireEffort(dir, stage, 0); got != w {
					t.Errorf("%s effort = %q, want %q", stage, got, w)
				}
				if stageDefaultModels[stage] == "opus" && resolveWireEffort(dir, stage, 0) == "" {
					t.Errorf("%s is an opus stage and left effort to the API default", stage)
				}
			}
		})
	}
}

// TestResolveWireEffortFeatureDevComplexityRaise: effort_auto raises
// feature-dev's low base by the routing complexity score, on the same buckets
// as AutoModelSelector.deriveEffort; it touches no other stage, and
// effort_auto: false keeps the base.
//
// Serial: sets the environment.
func TestResolveWireEffortFeatureDevComplexityRaise(t *testing.T) {
	dir := isolatedWorkspace(t)
	isolateEffortEnv(t)
	for score, w := range map[int]string{0: "low", 1: "low", 2: "low", 3: "medium", 5: "high", 8: "high"} {
		if got := resolveWireEffort(dir, state.StageFeatureDev, score); got != w {
			t.Errorf("feature-dev, complexity %d = %q, want %q", score, got, w)
		}
	}
	if got := resolveWireEffort(dir, state.StageFeatureValidate, 8); got != "low" {
		t.Errorf("feature-validate, complexity 8 = %q, want low (the raise is feature-dev's only)", got)
	}

	off := routedWorkspace(t, "model_routing:\n  effort_auto: false\n")
	if got := resolveWireEffort(off, state.StageFeatureDev, 8); got != "low" {
		t.Errorf("effort_auto false, complexity 8 = %q, want low", got)
	}
	t.Setenv("NIGHTGAUGE_MODEL_ROUTING_EFFORT_AUTO", "false")
	if got := resolveWireEffort(dir, state.StageFeatureDev, 8); got != "low" {
		t.Errorf("effort_auto env false, complexity 8 = %q, want low", got)
	}
	t.Setenv("NIGHTGAUGE_MODEL_ROUTING_EFFORT_AUTO", "")

	// An explicit stage effort still wins over the raise.
	explicit := routedWorkspace(t, "model_routing:\n  stage_efforts:\n    feature-dev: low\n")
	if got := resolveWireEffort(explicit, state.StageFeatureDev, 8); got != "low" {
		t.Errorf("stage_efforts low, complexity 8 = %q, want the operator's low", got)
	}
	// Efficiency caps the raise at medium.
	t.Setenv("NIGHTGAUGE_PERFORMANCE_MODE", "efficiency")
	if got := resolveWireEffort(dir, state.StageFeatureDev, 8); got != "medium" {
		t.Errorf("efficiency, complexity 8 = %q, want medium", got)
	}
}
