package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/layout/layouttest"
)

// writeIssueContext writes a `.nightgauge/pipeline/issue-{N}.json` under
// dir and returns dir, so readApprovalFacts can be exercised against it.
func writeIssueContext(t *testing.T, issueNum int, body string) string {
	t.Helper()
	dir := t.TempDir()
	pipelineDir := layouttest.PipelineDir(t, dir)
	if err := os.MkdirAll(pipelineDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	path := filepath.Join(pipelineDir, fmt.Sprintf("issue-%d.json", issueNum))
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	return dir
}

func TestReadApprovalFacts_DependencyAnalysisPresent(t *testing.T) {
	dir := writeIssueContext(t, 42, `{
		"routing": {"risk_high": false},
		"requirements": {"summary": "bump deps"},
		"dependency_analysis": {"major_bumps_count": 2, "production_area": true},
		"labels": ["type:chore"]
	}`)

	facts := readApprovalFacts(dir, 42)
	if facts.DependencyMajorBumps != 2 {
		t.Errorf("DependencyMajorBumps = %d, want 2", facts.DependencyMajorBumps)
	}
	if !facts.IsProductionChange {
		t.Error("IsProductionChange = false, want true")
	}
}

// The critical no-over-fire case: an absent dependency_analysis block must
// leave the triggers off (zero / false), NOT default to high-impact.
func TestReadApprovalFacts_DependencyAnalysisAbsentDoesNotOverFire(t *testing.T) {
	dir := writeIssueContext(t, 43, `{
		"routing": {"risk_high": false},
		"requirements": {"summary": "small doc fix"},
		"labels": ["type:docs"]
	}`)

	facts := readApprovalFacts(dir, 43)
	if facts.DependencyMajorBumps != 0 {
		t.Errorf("DependencyMajorBumps = %d, want 0 (absent block must not over-fire)", facts.DependencyMajorBumps)
	}
	if facts.IsProductionChange {
		t.Error("IsProductionChange = true, want false (absent block must not over-fire)")
	}
}

func TestReadApprovalFacts_ZeroBumpsAndNonProduction(t *testing.T) {
	dir := writeIssueContext(t, 44, `{
		"dependency_analysis": {"major_bumps_count": 0, "production_area": false}
	}`)

	facts := readApprovalFacts(dir, 44)
	if facts.DependencyMajorBumps != 0 || facts.IsProductionChange {
		t.Errorf("present-but-empty block must yield no triggers, got bumps=%d prod=%v", facts.DependencyMajorBumps, facts.IsProductionChange)
	}
}

func TestReadApprovalFacts_MalformedJSONIsSafe(t *testing.T) {
	dir := writeIssueContext(t, 45, `{ this is not valid json `)

	facts := readApprovalFacts(dir, 45)
	if facts.DependencyMajorBumps != 0 || facts.IsProductionChange || facts.RiskHigh {
		t.Error("malformed JSON must yield a zero-value approvalFacts, not over-fire")
	}
}

func TestReadApprovalFacts_MissingFileIsSafe(t *testing.T) {
	dir := t.TempDir() // no issue context written
	facts := readApprovalFacts(dir, 99)
	if facts.DependencyMajorBumps != 0 || facts.IsProductionChange {
		t.Error("missing context file must yield a zero-value approvalFacts")
	}
}

// TestReadApprovalFacts_DecisionsText covers both forms of knowledge_path. The
// scheduler stamps it absolute, outside the worktree the gate runs in (#4390).
func TestReadApprovalFacts_DecisionsText(t *testing.T) {
	const decisions = "## ADR-001: consistency over availability\n"
	relative := filepath.Join(".nightgauge", "knowledge", "features", "46-x")

	tests := []struct {
		name     string
		absolute bool
		write    bool
		want     string
	}{
		{name: "absolute", absolute: true, write: true, want: decisions},
		{name: "relative", write: true, want: decisions},
		{name: "absolute missing", absolute: true},
		{name: "relative missing"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			knowledgePath := relative
			if tt.absolute {
				knowledgePath = t.TempDir()
			}
			body, err := json.Marshal(map[string]any{
				"knowledge_path": knowledgePath,
				"requirements":   map[string]any{"summary": "fix a bug"},
			})
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			workdir := writeIssueContext(t, 46, string(body))

			if tt.write {
				dir := knowledgePath
				if !tt.absolute {
					dir = filepath.Join(workdir, relative)
				}
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatalf("mkdir: %v", err)
				}
				if err := os.WriteFile(filepath.Join(dir, "decisions.md"), []byte(decisions), 0o644); err != nil {
					t.Fatalf("write: %v", err)
				}
			}

			facts := readApprovalFacts(workdir, 46)
			if facts.DecisionsText != tt.want {
				t.Errorf("DecisionsText = %q, want %q", facts.DecisionsText, tt.want)
			}
			if facts.Summary != "fix a bug" {
				t.Errorf("Summary = %q, want the other facts still loaded", facts.Summary)
			}
		})
	}
}

// TestApprovalGateCmd_CountsSignalsFromDecisionsFile runs the command on an
// issue whose only trade-off signals are in decisions.md. An approval file keeps
// the command from calling os.Exit; high_impact shows the signals were counted.
func TestApprovalGateCmd_CountsSignalsFromDecisionsFile(t *testing.T) {
	t.Setenv("NIGHTGAUGE_CONFIG_HOME", t.TempDir())
	knowledgeDir := t.TempDir()
	decisions := "We weighed build vs buy, and sync vs async delivery.\n"
	if err := os.WriteFile(filepath.Join(knowledgeDir, "decisions.md"), []byte(decisions), 0o644); err != nil {
		t.Fatalf("write decisions: %v", err)
	}
	body, err := json.Marshal(map[string]any{
		"knowledge_path": knowledgeDir,
		"requirements":   map[string]any{"summary": "fix a bug"},
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	workdir := writeIssueContext(t, 47, string(body))
	approval := filepath.Join(layouttest.PipelineDir(t, workdir), "approval-47.json")
	if err := os.WriteFile(approval, []byte(`{"approved": true}`), 0o644); err != nil {
		t.Fatalf("write approval: %v", err)
	}

	out := runApprovalGateJSON(t, 47, workdir)
	var res struct {
		HighImpact bool `json:"high_impact"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		t.Fatalf("stdout is not JSON: %v\nstdout: %q", err, out)
	}
	if !res.HighImpact {
		t.Errorf("high_impact = false, want true from decisions.md alone\nstdout: %s", out)
	}
}

// runApprovalGateJSON runs `approval-gate <issue> --json` and returns its stdout.
func runApprovalGateJSON(t *testing.T, issueNum int, workdir string) []byte {
	t.Helper()
	origStdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	os.Stdout = w
	cmd := approvalGateCmd()
	cmd.SetArgs([]string{fmt.Sprint(issueNum), "--workdir", workdir, "--json"})
	runErr := cmd.Execute()
	w.Close()
	os.Stdout = origStdout
	out, _ := io.ReadAll(r)
	if runErr != nil {
		t.Fatalf("Execute: %v", runErr)
	}
	return out
}

// TestApprovalGateCmd_DisabledEmitsJSON pins the --json contract on the
// gate-disabled short-circuit: exit 0 with a parseable ApprovalResult on
// stdout. The pre-fix plain-text line made the VSCode pre-check's JSON.parse
// throw and log a spurious "binary error" on every disabled-gate run
// (the dogfood workspace, 2026-07-11).
func TestApprovalGateCmd_DisabledEmitsJSON(t *testing.T) {
	dir := t.TempDir()
	cfgDir := filepath.Join(dir, ".nightgauge")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	cfg := "owner: testorg\npipeline:\n  architecture_approval:\n    enabled: false\n"
	if err := os.WriteFile(filepath.Join(cfgDir, "config.yaml"), []byte(cfg), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	// Hermetic machine tier.
	t.Setenv("NIGHTGAUGE_CONFIG_HOME", t.TempDir())

	out := runApprovalGateJSON(t, 42, dir)
	var res struct {
		RequiresApproval bool     `json:"requires_approval"`
		Reasons          []string `json:"reasons"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		t.Fatalf("stdout is not JSON (the pre-fix bug): %v\nstdout: %q", err, string(out))
	}
	if res.RequiresApproval {
		t.Errorf("requires_approval = true on disabled gate, want false")
	}
	if len(res.Reasons) == 0 || !strings.Contains(res.Reasons[0], "gate disabled") {
		t.Errorf("reasons = %v, want gate-disabled reason", res.Reasons)
	}
}
