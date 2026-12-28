package main

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/knowledge/okf"
	"github.com/nightgauge/nightgauge/internal/layout/layouttest"
)

func writeKB(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, ".nightgauge", "knowledge", filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// runValidate executes the validate command, capturing whatever it prints to
// os.Stdout (the command writes JSON there directly, not to cmd.OutOrStdout).
func runValidate(t *testing.T, args ...string) (string, error) {
	t.Helper()
	orig := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w
	defer func() { os.Stdout = orig }()

	cmd := knowledgeValidateCmd()
	cmd.SetOut(&strings.Builder{})
	cmd.SetErr(&strings.Builder{})
	cmd.SetArgs(args)
	err := cmd.Execute()

	_ = w.Close()
	buf := make([]byte, 1<<16)
	n, _ := r.Read(buf)
	return string(buf[:n]), err
}

func TestKnowledgeValidateConformance_ExitsNonZeroAndNamesEveryViolation(t *testing.T) {
	root := t.TempDir()
	writeKB(t, root, "features/1-ok/PRD.md", "---\ntype: prd\n---\n\n# PRD\n")
	writeKB(t, root, "features/2-bare/PRD.md", "# PRD\n\nNo block.\n")

	out, err := runValidate(t, "--conformance", "--json", "--workdir", root)
	if err == nil {
		t.Fatal("expected a non-zero exit on a violation")
	}

	// The exit code must follow the verdict even under --json: the JSON branch
	// used to return right after encoding, so every scripted caller saw
	// success no matter what the check found.
	var decoded struct {
		Valid      bool `json:"valid"`
		Violations []struct {
			Path   string `json:"path"`
			Reason string `json:"reason"`
		} `json:"violations"`
	}
	if jerr := json.Unmarshal([]byte(out), &decoded); jerr != nil {
		t.Fatalf("decode %q: %v", out, jerr)
	}
	if decoded.Valid {
		t.Error("valid=true alongside a violation")
	}
	if len(decoded.Violations) != 1 || decoded.Violations[0].Path != "features/2-bare/PRD.md" {
		t.Fatalf("violations = %+v", decoded.Violations)
	}
	if decoded.Violations[0].Reason != "no_frontmatter" {
		t.Errorf("reason = %q", decoded.Violations[0].Reason)
	}
}

func TestKnowledgeValidateConformance_CleanBaseExitsZero(t *testing.T) {
	root := t.TempDir()
	writeKB(t, root, "features/1-ok/PRD.md", "---\ntype: prd\n---\n\n# PRD\n")
	writeKB(t, root, "README.md", "# Knowledge Base\n")

	out, err := runValidate(t, "--conformance", "--json", "--workdir", root)
	if err != nil {
		t.Fatalf("clean base should exit zero: %v (%s)", err, out)
	}
	if !strings.Contains(out, `"violations": []`) {
		t.Errorf("expected an empty violations list, got %s", out)
	}
}

func TestKnowledgeValidateConformance_FixMigratesAPreContractBase(t *testing.T) {
	root := t.TempDir()
	writeKB(t, root, "features/7-legacy/PRD.md", "# PRD: #7\n\nWritten before the contract existed.\n")
	writeKB(t, root, "features/7-legacy/decisions.md", "---\ntags: [a]\n---\n\n# Decisions: #7\n")
	writeKB(t, root, "architecture/pattern.md", "# A pattern\n")
	// An unparseable block is reported, never guessed at.
	writeKB(t, root, "features/8-broken/PRD.md", "---\ntype: prd\n bad: [\n---\n\n# PRD\n")

	_, err := runValidate(t, "--conformance", "--fix", "--json", "--workdir", root)
	if err == nil {
		t.Fatal("the unparseable entry should still fail the run after --fix")
	}

	kb := filepath.Join(root, ".nightgauge", "knowledge")
	for rel, wantType := range map[string]string{
		"features/7-legacy/PRD.md":       okf.TypePRD,
		"features/7-legacy/decisions.md": okf.TypeDecisions,
		"architecture/pattern.md":        okf.TypeArchitecture,
	} {
		block, perr := okf.ParseFrontmatterFile(filepath.Join(kb, filepath.FromSlash(rel)))
		if perr != nil {
			t.Fatalf("%s: %v", rel, perr)
		}
		if block == nil || block.Type != wantType {
			t.Errorf("%s type = %+v, want %q", rel, block, wantType)
		}
		if block.Generated == nil || block.Generated.By != "process:knowledge-migrate" {
			t.Errorf("%s generated = %+v", rel, block.Generated)
		}
	}

	// The body survived the migration.
	data, rerr := os.ReadFile(filepath.Join(kb, "features", "7-legacy", "PRD.md"))
	if rerr != nil {
		t.Fatal(rerr)
	}
	if !strings.Contains(string(data), "Written before the contract existed.") {
		t.Errorf("migration lost the body:\n%s", data)
	}

	// The pre-existing tag survived too.
	block, perr := okf.ParseFrontmatterFile(filepath.Join(kb, "features", "7-legacy", "decisions.md"))
	if perr != nil {
		t.Fatal(perr)
	}
	if len(block.Tags) != 1 || block.Tags[0] != "a" {
		t.Errorf("migration dropped existing frontmatter: %+v", block.Tags)
	}

	// The malformed one was left exactly as it was.
	broken, rerr := os.ReadFile(filepath.Join(kb, "features", "8-broken", "PRD.md"))
	if rerr != nil {
		t.Fatal(rerr)
	}
	if !strings.Contains(string(broken), " bad: [") {
		t.Errorf("--fix rewrote an unparseable block:\n%s", broken)
	}
}

func TestKnowledgeValidate_RejectsInvalidFlagCombinations(t *testing.T) {
	root := t.TempDir()
	writeKB(t, root, "features/1-ok/PRD.md", "---\ntype: prd\n---\n\n# PRD\n")

	if _, err := runValidate(t, "--workdir", root); err == nil {
		t.Error("no issue number and no --conformance should be an error")
	}
	if _, err := runValidate(t, "1", "--fix", "--workdir", root); err == nil {
		t.Error("--fix on the per-issue path should be an error")
	}
}

func TestKnowledgeValidateConformance_FixLeavesNGViolationsAlone(t *testing.T) {
	root := t.TempDir()
	authored := "---\ntype: decisions\ngenerated:\n  by: human:octocat\nng:\n  lifecycle: stale\n---\n\n# D\n"
	writeKB(t, root, "features/1-ng/decisions.md", authored)
	writeKB(t, root, "features/2-bare/PRD.md", "# PRD\n")
	writeKB(t, root, "features/3-both/PRD.md", "---\nng:\n  lifecycle: stale\n---\n\n# PRD\n")

	out, err := runValidate(t, "--conformance", "--fix", "--json", "--workdir", root)
	if err == nil {
		t.Fatal("the ng violation should still fail the run after --fix")
	}
	var decoded struct {
		Violations []struct {
			Path   string `json:"path"`
			Reason string `json:"reason"`
			Key    string `json:"key"`
		} `json:"violations"`
		Repaired []string `json:"repaired"`
	}
	if jerr := json.Unmarshal([]byte(out), &decoded); jerr != nil {
		t.Fatalf("decode %q: %v", out, jerr)
	}
	if got := strings.Join(decoded.Repaired, " "); got != "features/2-bare/PRD.md features/3-both/PRD.md" {
		t.Errorf("repaired = %v, want only the entries without a block or a type", decoded.Repaired)
	}
	// Both ng violations remain, also on the entry that did get its type.
	if len(decoded.Violations) != 2 {
		t.Errorf("violations = %+v, want 2", decoded.Violations)
	}
	for _, v := range decoded.Violations {
		if v.Reason != "ng_unknown_value" || v.Key != "ng.lifecycle" {
			t.Errorf("violation = %+v", v)
		}
	}

	data, rerr := os.ReadFile(filepath.Join(root, ".nightgauge", "knowledge", "features", "1-ng", "decisions.md"))
	if rerr != nil {
		t.Fatal(rerr)
	}
	if string(data) != authored {
		t.Errorf("--fix rewrote an entry that only breaks the ng contract:\n%s", data)
	}
}

func TestKnowledgeValidateConformance_ReadsTheWorkspaceRegistry(t *testing.T) {
	root := t.TempDir()
	registry := "schema_version: 1\ncapabilities:\n  - id: known\n    title: Known\n    status: ga\n" +
		"    disposition: core\n    surfaces: [cli]\n    docs: [README.md]\n    owns: [cmd/**]\n"
	if err := os.WriteFile(filepath.Join(root, "capabilities.yaml"), []byte(registry), 0o644); err != nil {
		t.Fatal(err)
	}
	writeKB(t, root, "architecture/a.md", "---\ntype: architecture\nng: {capability: known}\n---\n\n# A\n")
	if out, err := runValidate(t, "--conformance", "--json", "--workdir", root); err != nil {
		t.Fatalf("a defined capability should pass: %v (%s)", err, out)
	}

	writeKB(t, root, "architecture/b.md", "---\ntype: architecture\nng: {capability: unknown}\n---\n\n# B\n")
	for _, args := range [][]string{{"--conformance"}, {"--conformance", "--fix"}} {
		out, err := runValidate(t, append(args, "--json", "--workdir", root)...)
		if err == nil || !strings.Contains(out, "ng_unknown_capability") {
			t.Errorf("%v: err = %v, out = %s; want ng_unknown_capability", args, err, out)
		}
	}
}

func TestKnowledgeValidateConformance_FixGoesOnPastAnEntryItCannotStamp(t *testing.T) {
	root := t.TempDir()
	writeKB(t, root, "features/1-x/PRD.md", "---\nng: {scope: a, <<: {scope: &x [*x]}}\n---\n\n# PRD\n")
	writeKB(t, root, "features/2-bare/PRD.md", "# PRD\n")
	out, err := runValidate(t, "--conformance", "--fix", "--json", "--workdir", root)
	if err == nil {
		t.Error("the entry that could not be stamped should still fail the run")
	}
	if !strings.Contains(out, `"repaired": [
    "features/2-bare/PRD.md"
  ]`) || !strings.Contains(out, "missing_type") {
		t.Errorf("out = %s", out)
	}
}

// validateStderr runs the command for its human-readable report.
func validateStderr(t *testing.T, args ...string) string {
	t.Helper()
	orig := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	defer func() { os.Stderr = orig }()
	if _, err := runValidate(t, args...); err == nil {
		t.Error("expected a non-zero exit")
	}
	_ = w.Close()
	data, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestKnowledgeValidate_TextReportNamesTheKeyAndHintsOnlyWhenItHelps(t *testing.T) {
	for _, form := range []struct {
		name, hint string
		args       []string
	}{
		{"sweep", "--conformance --fix", []string{"--conformance"}},
		{"issue", "knowledge stamp <path>", []string{"1"}},
	} {
		t.Run(form.name, func(t *testing.T) {
			root := t.TempDir()
			// The per-issue form also reads the issue's plan.
			plan := filepath.Join(layouttest.MkPlansDir(t, root), "1-x.md")
			if err := os.WriteFile(plan, []byte("# Plan\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			args := append(form.args, "--workdir", root)
			writeKB(t, root, "features/1-x/decisions.md", "---\ntype: decisions\nng: {lifecycle: stale}\n---\n\n# D\n")
			out := validateStderr(t, args...)
			if !strings.Contains(out, `ng_unknown_value (ng.lifecycle is "stale"`) {
				t.Errorf("the report does not name the key:\n%s", out)
			}
			if strings.Contains(out, form.hint) {
				t.Errorf("a repair hint that would not help:\n%s", out)
			}

			writeKB(t, root, "features/1-x/PRD.md", "# PRD\n")
			if out := validateStderr(t, args...); !strings.Contains(out, form.hint) {
				t.Errorf("no repair hint for an entry without a block:\n%s", out)
			}
		})
	}
}

// Without a plan file the decisions check returns no result, and the command
// used to dereference it (#4503).
func TestKnowledgeValidate_MissingPlanIsAnErrorNotAPanic(t *testing.T) {
	root := t.TempDir()
	layouttest.MkPlansDir(t, root)
	writeIndexFixtureFile(t, filepath.Join(root, ".nightgauge", "config.yaml"),
		"owner: nightgauge\nrepo: nightgauge\nknowledge:\n  require_decisions: true\n")
	writeKB(t, root, "features/999-x/PRD.md", "---\ntype: prd\n---\n\n# PRD\n")

	for _, args := range [][]string{{"999"}, {"999", "--json"}} {
		if stderr := validateStderr(t, append(args, "--workdir", root)...); !strings.Contains(stderr, "no plan file found") {
			t.Errorf("%v: stderr = %q, want it to name the missing plan", args, stderr)
		}
	}
}
