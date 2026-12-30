package execution

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/nightgauge/nightgauge/internal/intelligence/tokens"
	"github.com/nightgauge/nightgauge/internal/state"
)

func capture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// What a finished process spent is read back from real captures of each kind.
func TestReadProcessUsage(t *testing.T) {
	const twoResults = "claude_stream_subagent_multi_result.jsonl"
	claude := capture(t, "claude_stream_real_capture.jsonl")
	// A stopped process never writes its result event.
	stopped := claude[:bytes.LastIndex(bytes.TrimSpace(claude), []byte("\n"))]

	for _, tc := range []struct {
		name, adapter, model string
		output               []byte
		source               string
		// cost is checked for a CLI's own figure; a computed one is recomputed.
		cost float64
	}{
		{"claude reports its cost", "claude", "", claude, state.CostSourceNative, 0.0107762},
		{"claude's cost is cumulative", "claude", "", capture(t, twoResults), state.CostSourceNative, 0.0335836},
		{"claude stopped early", "claude", "", stopped, state.CostSourceComputed, 0},
		{"noise around the events", "claude", "", append([]byte("warning: x\n\n"), claude...), state.CostSourceNative, 0.0107762},
		{"codex reports tokens only", "codex", "gpt-5.5", capture(t, "codex_stream_real_capture.jsonl"), state.CostSourceComputed, 0},
		{"no model to price", "codex", "", capture(t, "codex_stream_real_capture.jsonl"), state.CostSourceUnknown, 0},
		{"no usage at all", "claude", "opus", []byte("not logged in\n"), state.CostSourceUnknown, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "log")
			if err := os.WriteFile(path, tc.output, 0o600); err != nil {
				t.Fatal(err)
			}
			got, err := ReadProcessUsage(tc.adapter, tc.model, path)
			if err != nil {
				t.Fatal(err)
			}
			if got.CostSource != tc.source {
				t.Errorf("cost source = %q, want %q (%+v)", got.CostSource, tc.source, got)
			}
			want := tc.cost
			if tc.source == state.CostSourceComputed {
				want, _ = tokens.CalculateCostFor(tc.adapter, got.Model, got.Tokens)
				if want <= 0 {
					t.Errorf("computed cost = %v for %+v", want, got)
				}
			}
			if got.CostUSD != want {
				t.Errorf("cost = %v, want %v", got.CostUSD, want)
			}
			if tc.source != state.CostSourceUnknown && (got.Model == "" || got.Tokens.Output == 0) {
				t.Errorf("model or tokens missing: %+v", got)
			}
		})
	}
	if _, err := ReadProcessUsage("claude", "", filepath.Join(t.TempDir(), "none")); err == nil {
		t.Error("a missing log must be an error")
	}
}

// OpenCode's stream names no model: the one it was started with is recorded as
// a stage's is.
func TestReadProcessUsageNamesOpenCodesModel(t *testing.T) {
	path := filepath.Join("testdata", "opencode_stream_cloud_capture.jsonl")
	got, err := ReadProcessUsage("opencode", "anthropic/claude-sonnet-5", path)
	if err != nil {
		t.Fatal(err)
	}
	if got.Model != "claude-sonnet-5" || got.CostSource != state.CostSourceComputed || got.CostUSD <= 0 {
		t.Errorf("usage = %+v", got)
	}
}
