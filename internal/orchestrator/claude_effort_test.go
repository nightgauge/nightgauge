package orchestrator

import (
	"context"
	"testing"

	"github.com/nightgauge/nightgauge/internal/execution/adapters"
	"github.com/nightgauge/nightgauge/internal/state"
	"github.com/nightgauge/nightgauge/pkg/types"
)

// resolveClaudeEffort: the extension's `--effort` rules for a stage Go starts
// on the claude CLI itself (#4569).
//
// Serial: sets the effort environment variables.
func TestResolveClaudeEffort(t *testing.T) {
	const stageEnv = "NIGHTGAUGE_PIPELINE_STAGE_EFFORT_FEATURE_DEV"
	for _, tc := range []struct {
		name  string
		model string
		score int
		env   map[string]string
		want  string
	}{
		{name: "the built-in default", model: "opus", want: "low"},
		{name: "a configured default", model: "opus", env: map[string]string{"NIGHTGAUGE_MODEL_ROUTING_DEFAULT_EFFORT": "high"}, want: "high"},
		{name: "a stage's own effort", model: "sonnet", env: map[string]string{stageEnv: "xhigh"}, want: "xhigh"},
		{name: "the mode's ceiling", model: "opus", env: map[string]string{stageEnv: "max", "NIGHTGAUGE_PERFORMANCE_MODE": "efficiency"}, want: "medium"},
		{name: "a concrete id", model: "claude-opus-5-6", want: "low"},
		{name: "a model without effort levels", model: "claude-haiku-4-5-20251001", env: map[string]string{stageEnv: "high"}, want: ""},
		{name: "a model the registry does not know", model: "my-local-model", env: map[string]string{stageEnv: "high"}, want: ""},
		{name: "no model", model: "", env: map[string]string{stageEnv: "high"}, want: ""},
		{name: "fable takes its own default", model: "fable", want: "high"},
		{name: "fable raises a lower stage effort", model: "fable", env: map[string]string{stageEnv: "medium"}, want: "high"},
		{name: "fable keeps a higher stage effort", model: "fable", env: map[string]string{stageEnv: "xhigh"}, want: "xhigh"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := isolatedWorkspace(t)
			isolateEffortEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			if got := resolveClaudeEffort(dir, state.StageFeatureDev, tc.score, tc.model); got != tc.want {
				t.Errorf("resolveClaudeEffort(%q) = %q, want %q", tc.model, got, tc.want)
			}
		})
	}
}

// A run started from the command line dispatches every claude stage with the
// resolved effort, and hands each stage the run's output callback (#4569,
// #4570).
//
// Serial: sets the adapter and effort environment variables.
func TestRunPipeline_ClaudeStagesCarryEffortAndOutput(t *testing.T) {
	isolateRoutingEnv(t)
	isolateEffortEnv(t)
	t.Setenv("NIGHTGAUGE_ADAPTER", "")
	t.Setenv("NIGHTGAUGE_MODEL_ROUTING_DEFAULT_EFFORT", "medium")
	root := gitWorkspace(t)
	adapterByStage := map[state.PipelineStage]string{}
	for _, stage := range descentFixtureStages {
		adapterByStage[stage] = "claude"
	}
	writeDescentFixtureConfig(t, root, adapterByStage)
	runner := &descentStageRunner{}
	s := newDescentTestScheduler(t, root, runner, NewRetryEngine(DefaultRetryConfig()), adapters.NewClaudeAdapter())
	type output struct{ stage, stream, line string }
	var got []output
	s.OnStageOutput(func(_ string, _ int, stage, stream, line string) {
		got = append(got, output{stage, stream, line})
	})

	s.runPipeline(context.Background(), types.BoardItem{Number: 994569, Repo: "nightgauge/nightgauge", ID: "item-994569"})

	calls := runner.captured()
	if len(calls) == 0 {
		t.Fatal("no stage dispatched; the fixture is wrong, not the assertion")
	}
	for _, params := range calls {
		want := resolveClaudeEffort(root, params.Stage, 0, params.Model)
		if want == "" {
			t.Fatalf("fixture: stage %s runs on %q, which has no effort to assert", params.Stage, params.Model)
		}
		if params.Effort != want {
			t.Errorf("stage %s on %s dispatched with effort %q, want %q", params.Stage, params.Model, params.Effort, want)
		}
		if recorded := params.Runtime.Snapshot().StageEfforts[string(params.Stage)]; recorded != params.Effort {
			t.Errorf("stage %s records effort %q, dispatched %q", params.Stage, recorded, params.Effort)
		}
		opts := stageOptionsFromParams(params)
		if opts.Streamer == nil {
			t.Fatalf("stage %s was dispatched without the run's output callback", params.Stage)
		}
		got = nil
		opts.Streamer.OnOutput("stdout", []byte("{\"type\":\"system\"}\n"))
		if want := (output{string(params.Stage), "stdout", `{"type":"system"}`}); len(got) != 1 || got[0] != want {
			t.Errorf("stage %s output = %+v, want %+v", params.Stage, got, want)
		}
	}
}

// Without a listener a stage has no streamer at all: a typed nil would be
// called.
func TestStageStreamerIsNilWithoutAListener(t *testing.T) {
	t.Parallel()
	if got := (&Scheduler{}).stageStreamer("o/r", 1, state.StageFeatureDev); got != nil {
		t.Errorf("stageStreamer = %#v, want nil", got)
	}
}
