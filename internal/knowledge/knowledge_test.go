package knowledge_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/knowledge"
)

// mkTempRoot creates a temporary directory and returns a cleanup function.
func mkTempRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "knowledge-test-*")
	if err != nil {
		t.Fatalf("mkTempRoot: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func TestScaffold_CreatesDirectoryAndFiles(t *testing.T) {
	root := mkTempRoot(t)

	result, err := knowledge.Scaffold(root, 42, "Add photo upload", []string{"User can upload JPEG", "Max 5 MB"})
	if err != nil {
		t.Fatalf("Scaffold: %v", err)
	}

	if result.Skipped {
		t.Error("expected Skipped=false on first call")
	}
	if len(result.FilesCreated) != 2 {
		t.Errorf("expected 2 files created, got %d: %v", len(result.FilesCreated), result.FilesCreated)
	}

	prdAbs := filepath.Join(root, result.PRDPath)
	prdContent, err := os.ReadFile(prdAbs)
	if err != nil {
		t.Fatalf("read PRD.md: %v", err)
	}
	if !strings.Contains(string(prdContent), "# PRD: #42 — Add photo upload") {
		t.Errorf("PRD.md missing expected title, got:\n%s", prdContent)
	}
	if !strings.Contains(string(prdContent), "User can upload JPEG") {
		t.Errorf("PRD.md missing acceptance criteria, got:\n%s", prdContent)
	}
	// The scaffold seeds the full PRD structure, including the embedded TRD
	// (Technical Approach) and embedded QRD (Quality & Non-Functional
	// Requirements) sections. These headings MUST stay in parity with the
	// TypeScript SDK's KnowledgeService.renderPrdBody().
	for _, heading := range []string{
		"## Summary",
		"## User Story",
		"## Acceptance Criteria",
		"## Technical Approach",
		"## Quality & Non-Functional Requirements",
		"## Out of Scope",
		"## Status",
	} {
		if !strings.Contains(string(prdContent), heading) {
			t.Errorf("PRD.md missing %q section, got:\n%s", heading, prdContent)
		}
	}

	decisionsAbs := filepath.Join(root, result.DecisionsPath)
	decisionsContent, err := os.ReadFile(decisionsAbs)
	if err != nil {
		t.Fatalf("read decisions.md: %v", err)
	}
	if !strings.Contains(string(decisionsContent), "# Decisions: #42 — Add photo upload") {
		t.Errorf("decisions.md missing expected title, got:\n%s", decisionsContent)
	}
}

func TestScaffold_Idempotent(t *testing.T) {
	root := mkTempRoot(t)

	first, err := knowledge.Scaffold(root, 100, "Test Issue", nil)
	if err != nil {
		t.Fatalf("first Scaffold: %v", err)
	}
	if first.Skipped {
		t.Error("expected Skipped=false on first call")
	}

	second, err := knowledge.Scaffold(root, 100, "Test Issue", nil)
	if err != nil {
		t.Fatalf("second Scaffold: %v", err)
	}
	if !second.Skipped {
		t.Error("expected Skipped=true on second call")
	}
	if second.KnowledgePath != first.KnowledgePath {
		t.Errorf("knowledge path changed between calls: %q vs %q", first.KnowledgePath, second.KnowledgePath)
	}

	// Verify original files are unchanged.
	prdAbs := filepath.Join(root, first.PRDPath)
	content, err := os.ReadFile(prdAbs)
	if err != nil {
		t.Fatalf("read PRD.md after idempotent call: %v", err)
	}
	if !strings.Contains(string(content), "# PRD: #100 — Test Issue") {
		t.Errorf("PRD.md was overwritten by second call")
	}
}

// The issue number identifies the directory, not the title (#4393).
func TestScaffold_ReusesTheIssueDirectory(t *testing.T) {
	for _, category := range []string{"features", "epics"} {
		t.Run(category, func(t *testing.T) {
			root := mkTempRoot(t)
			base := filepath.Join(root, ".nightgauge", "knowledge")
			for _, dir := range []string{category + "/42-old-title", "features/421-other"} {
				if err := os.MkdirAll(filepath.Join(base, dir), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			got, err := knowledge.Scaffold(root, 42, "New title", nil)
			if err != nil {
				t.Fatal(err)
			}
			want := filepath.Join(".nightgauge", "knowledge", category, "42-old-title")
			if !got.Skipped || got.KnowledgePath != want {
				t.Errorf("Scaffold = %q (skipped=%v), want %q reused", got.KnowledgePath, got.Skipped, want)
			}
			if dirs, _ := filepath.Glob(filepath.Join(base, "*", "42-*")); len(dirs) != 1 {
				t.Errorf("directories for #42 = %v, want one", dirs)
			}
		})
	}
	t.Run("features before epics", func(t *testing.T) {
		root := mkTempRoot(t)
		for _, dir := range []string{"epics/42-z", "features/42-a"} {
			if err := os.MkdirAll(filepath.Join(root, ".nightgauge", "knowledge", dir), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		got, err := knowledge.Scaffold(root, 42, "New title", nil)
		if err != nil {
			t.Fatal(err)
		}
		if filepath.Base(got.KnowledgePath) != "42-a" {
			t.Errorf("Scaffold = %q, want features/42-a", got.KnowledgePath)
		}
	})
	t.Run("another issue's prefix", func(t *testing.T) {
		root := mkTempRoot(t)
		if err := os.MkdirAll(filepath.Join(root, ".nightgauge", "knowledge", "features", "421-other"), 0o755); err != nil {
			t.Fatal(err)
		}
		got, err := knowledge.Scaffold(root, 42, "New title", nil)
		if err != nil {
			t.Fatal(err)
		}
		if got.Skipped || filepath.Base(got.KnowledgePath) != "42-new-title" {
			t.Errorf("Scaffold = %q (skipped=%v), want a new 42-new-title", got.KnowledgePath, got.Skipped)
		}
	})
}

func TestPruneEmpty_DeletesEmptyFiles(t *testing.T) {
	root := mkTempRoot(t)

	// Create a knowledge entry with only boilerplate content.
	result, err := knowledge.Scaffold(root, 200, "Empty Feature", nil)
	if err != nil {
		t.Fatalf("Scaffold: %v", err)
	}
	if result.Skipped {
		t.Fatal("expected directory to be created")
	}

	pruned, err := knowledge.PruneEmpty(root, false)
	if err != nil {
		t.Fatalf("PruneEmpty: %v", err)
	}
	if len(pruned) != 1 {
		t.Errorf("expected 1 pruned entry, got %d: %v", len(pruned), pruned)
	}

	// Verify directory was removed.
	absPath := filepath.Join(root, result.KnowledgePath)
	if _, statErr := os.Stat(absPath); !os.IsNotExist(statErr) {
		t.Error("expected directory to be deleted after prune")
	}
}

func TestPruneEmpty_DryRun(t *testing.T) {
	root := mkTempRoot(t)

	result, err := knowledge.Scaffold(root, 201, "Dry Run Feature", nil)
	if err != nil {
		t.Fatalf("Scaffold: %v", err)
	}

	pruned, err := knowledge.PruneEmpty(root, true)
	if err != nil {
		t.Fatalf("PruneEmpty dry-run: %v", err)
	}
	if len(pruned) != 1 {
		t.Errorf("expected 1 pruned entry in dry-run, got %d", len(pruned))
	}

	// Verify directory still exists in dry-run.
	absPath := filepath.Join(root, result.KnowledgePath)
	if _, statErr := os.Stat(absPath); statErr != nil {
		t.Error("expected directory to survive dry-run prune")
	}
}

func TestPruneEmpty_PreservesSubstantiveFiles(t *testing.T) {
	root := mkTempRoot(t)

	result, err := knowledge.Scaffold(root, 300, "Substantive Feature", nil)
	if err != nil {
		t.Fatalf("Scaffold: %v", err)
	}

	// Overwrite PRD.md with substantive content (≥30 real chars).
	prdAbs := filepath.Join(root, result.PRDPath)
	substantiveContent := "This PRD has enough real content to pass the substantive threshold.\n"
	if err := os.WriteFile(prdAbs, []byte(substantiveContent), 0o644); err != nil {
		t.Fatalf("write substantive PRD.md: %v", err)
	}

	pruned, err := knowledge.PruneEmpty(root, false)
	if err != nil {
		t.Fatalf("PruneEmpty: %v", err)
	}
	if len(pruned) != 0 {
		t.Errorf("expected 0 pruned entries for substantive file, got %d: %v", len(pruned), pruned)
	}

	// Verify directory was NOT removed.
	absPath := filepath.Join(root, result.KnowledgePath)
	if _, statErr := os.Stat(absPath); statErr != nil {
		t.Error("expected substantive directory to survive prune")
	}
}

func TestGenerateIndex_OKF(t *testing.T) {
	root := mkTempRoot(t)

	if _, err := knowledge.Scaffold(root, 10, "First Feature", nil); err != nil {
		t.Fatalf("Scaffold 10: %v", err)
	}
	if _, err := knowledge.Scaffold(root, 20, "Second Feature", nil); err != nil {
		t.Fatalf("Scaffold 20: %v", err)
	}
	if _, err := knowledge.ScaffoldRepoTopic(root, knowledge.RepoTopicArchitecture, "layering"); err != nil {
		t.Fatalf("ScaffoldRepoTopic: %v", err)
	}

	relPath, err := knowledge.GenerateIndex(root)
	if err != nil {
		t.Fatalf("GenerateIndex: %v", err)
	}
	if filepath.Base(relPath) != "index.md" {
		t.Fatalf("GenerateIndex returned %q, want an index.md", relPath)
	}

	kb := filepath.Join(root, ".nightgauge", "knowledge")
	content, err := os.ReadFile(filepath.Join(root, relPath))
	if err != nil {
		t.Fatalf("read index.md: %v", err)
	}
	body := string(content)

	// The root index is itself a conformant OKF document.
	block, err := knowledge.ParseFrontmatter(body)
	if err != nil {
		t.Fatalf("root index frontmatter: %v", err)
	}
	if block == nil || block.Type != knowledge.TypeIndex {
		t.Fatalf("root index type = %+v", block)
	}
	if block.Raw["okf_version"] != knowledge.OKFVersion {
		t.Errorf("okf_version = %v, want %q", block.Raw["okf_version"], knowledge.OKFVersion)
	}

	// Sections per category, bullets per entry, bundle-absolute links.
	for _, want := range []string{
		"# Features",
		"# Architecture",
		"* [PRD: #10 — First Feature](/features/10-first-feature/PRD.md)",
		"(/architecture/layering.md)",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("index.md missing %q:\n%s", want, body)
		}
	}

	// Per-category index pages exist and are conformant too.
	for _, cat := range []string{"features", "architecture"} {
		catIndex := filepath.Join(kb, cat, "index.md")
		data, readErr := os.ReadFile(catIndex)
		if readErr != nil {
			t.Fatalf("read %s: %v", catIndex, readErr)
		}
		catBlock, parseErr := knowledge.ParseFrontmatter(string(data))
		if parseErr != nil || catBlock == nil || catBlock.Type != knowledge.TypeIndex {
			t.Errorf("%s frontmatter = %+v (%v)", catIndex, catBlock, parseErr)
		}
	}

	// README.md is not written anywhere under the knowledge root.
	if _, statErr := os.Stat(filepath.Join(kb, "README.md")); statErr == nil {
		t.Error("GenerateIndex still writes a root README.md")
	}

	// The generated index does not index itself.
	if strings.Contains(body, "/index.md") || strings.Contains(body, "/log.md") {
		t.Errorf("index.md lists reserved navigation files as entries:\n%s", body)
	}
}

// TestGenerateIndex_Deterministic guards the property the old map-iterating
// table did not have: the same tree must produce the same index, or every
// regeneration reads as a diff.
func TestGenerateIndex_Deterministic(t *testing.T) {
	root := mkTempRoot(t)
	for _, n := range []int{3, 1, 2} {
		if _, err := knowledge.Scaffold(root, n, fmt.Sprintf("Feature %d", n), nil); err != nil {
			t.Fatal(err)
		}
	}
	for _, topic := range knowledge.ValidRepoTopicTypes {
		if _, err := knowledge.ScaffoldRepoTopic(root, topic, "slug"); err != nil {
			t.Fatal(err)
		}
	}

	rel, err := knowledge.GenerateIndex(root)
	if err != nil {
		t.Fatal(err)
	}
	first, err := os.ReadFile(filepath.Join(root, rel))
	if err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 5; i++ {
		if _, err := knowledge.GenerateIndex(root); err != nil {
			t.Fatal(err)
		}
		again, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatal(err)
		}
		// generated.at moves; the sections and bullets must not.
		if bodyOf(t, string(again)) != bodyOf(t, string(first)) {
			t.Fatalf("index run %d differs:\n--- first ---\n%s\n--- again ---\n%s", i, first, again)
		}
	}
}

// bodyOf strips the frontmatter block, whose generated.at legitimately changes
// between runs.
func bodyOf(t *testing.T, content string) string {
	t.Helper()
	_, body := knowledge.SplitFrontmatter(content)
	return body
}

// TestGenerateIndex_TitlesAndDescriptionsComeFromFrontmatter pins the
// progressive-disclosure value of the index: a reader should be able to pick
// an entry without opening it.
func TestGenerateIndex_TitlesAndDescriptionsComeFromFrontmatter(t *testing.T) {
	root := mkTempRoot(t)
	dir := filepath.Join(root, ".nightgauge", "knowledge", "architecture")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "titled.md"),
		[]byte("---\ntype: architecture\ntitle: The Layering Rule\ndescription: Why the Go binary owns determinism.\n---\n\n# Ignore this H1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// No frontmatter title or description: falls back to the H1 and the first
	// prose paragraph.
	if err := os.WriteFile(filepath.Join(dir, "untitled.md"),
		[]byte("---\ntype: architecture\n---\n\n# Fallback Heading\n\nThe first real paragraph.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	rel, err := knowledge.GenerateIndex(root)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(root, rel))
	if err != nil {
		t.Fatal(err)
	}
	body := string(data)

	if !strings.Contains(body, "* [The Layering Rule](/architecture/titled.md) - Why the Go binary owns determinism.") {
		t.Errorf("frontmatter title/description not used:\n%s", body)
	}
	if !strings.Contains(body, "* [Fallback Heading](/architecture/untitled.md) - The first real paragraph.") {
		t.Errorf("H1/first-paragraph fallback not used:\n%s", body)
	}
}

func TestGenerateIndex_EmptyKnowledgeRoot(t *testing.T) {
	root := mkTempRoot(t)

	// GenerateIndex on empty root should not error.
	relPath, err := knowledge.GenerateIndex(root)
	if err != nil {
		t.Fatalf("GenerateIndex on empty root: %v", err)
	}
	if relPath == "" {
		t.Error("expected a non-empty README.md path")
	}
}

func TestStats_EmptyReturnsEmptySlice(t *testing.T) {
	root := mkTempRoot(t)
	stats, err := knowledge.Stats(root)
	if err != nil {
		t.Fatalf("Stats on empty root: %v", err)
	}
	if len(stats) != 0 {
		t.Errorf("expected 0 entries, got %d", len(stats))
	}
}

func TestStats_ReturnsPerIssueByteCounts(t *testing.T) {
	root := mkTempRoot(t)

	// Scaffold two issues.
	_, err := knowledge.Scaffold(root, 42, "Add photo upload", nil)
	if err != nil {
		t.Fatalf("Scaffold 42: %v", err)
	}
	_, err = knowledge.Scaffold(root, 99, "Fix login bug", nil)
	if err != nil {
		t.Fatalf("Scaffold 99: %v", err)
	}

	stats, err := knowledge.Stats(root)
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if len(stats) != 2 {
		t.Fatalf("expected 2 entries, got %d", len(stats))
	}

	// Find issue 42 stats.
	var s42 *knowledge.IssueStats
	for i := range stats {
		if stats[i].IssueNumber == 42 {
			s42 = &stats[i]
		}
	}
	if s42 == nil {
		t.Fatal("stats missing entry for issue #42")
	}
	if s42.PRDBytes == 0 {
		t.Error("expected non-zero PRDBytes for issue #42")
	}
	if s42.DecisionsBytes == 0 {
		t.Error("expected non-zero DecisionsBytes for issue #42")
	}
	if s42.LastWrite == "" {
		t.Error("expected non-empty LastWrite for issue #42")
	}
}

func TestScaffoldRepoTopic_CreatesEntryAndCategoryFiles(t *testing.T) {
	cases := []struct {
		name      string
		topicType knowledge.RepoTopicType
		slug      string
	}{
		{"architecture entry", knowledge.RepoTopicArchitecture, "six-stage-pipeline"},
		{"glossary entry", knowledge.RepoTopicGlossary, "knowledge-path"},
		{"runbook entry", knowledge.RepoTopicRunbook, "recover-stuck-autonomous"},
		{"post-mortem entry", knowledge.RepoTopicPostMortem, "incident-2026-01"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := mkTempRoot(t)

			result, err := knowledge.ScaffoldRepoTopic(root, tc.topicType, tc.slug)
			if err != nil {
				t.Fatalf("ScaffoldRepoTopic: %v", err)
			}

			if result.Skipped {
				t.Error("expected Skipped=false on first call")
			}

			// Entry file must exist.
			entryAbs := filepath.Join(root, result.FilePath)
			content, err := os.ReadFile(entryAbs)
			if err != nil {
				t.Fatalf("read entry file: %v", err)
			}
			if !strings.Contains(string(content), tc.slug) {
				t.Errorf("entry file missing slug %q:\n%s", tc.slug, content)
			}
			if !strings.Contains(string(content), "---") {
				t.Errorf("entry file missing YAML frontmatter:\n%s", content)
			}

			// index.md and _template.md must exist (category was new). The
			// category page is index.md, not README.md: README.md is not a
			// filename an OKF bundle root can also use.
			categoryDir := filepath.Join(root, result.KnowledgePath)
			for _, fname := range []string{"index.md", "_template.md"} {
				if _, err := os.Stat(filepath.Join(categoryDir, fname)); err != nil {
					t.Errorf("expected %s in category dir: %v", fname, err)
				}
			}
			if _, err := os.Stat(filepath.Join(categoryDir, "README.md")); err == nil {
				t.Error("scaffold still writes a category README.md")
			}

			// FilesCreated must include the entry + index + _template.
			if len(result.FilesCreated) < 3 {
				t.Errorf("expected ≥3 files created, got %d: %v", len(result.FilesCreated), result.FilesCreated)
			}
		})
	}
}

func TestScaffoldRepoTopic_Idempotent(t *testing.T) {
	root := mkTempRoot(t)

	first, err := knowledge.ScaffoldRepoTopic(root, knowledge.RepoTopicGlossary, "wave")
	if err != nil {
		t.Fatalf("first ScaffoldRepoTopic: %v", err)
	}
	if first.Skipped {
		t.Error("expected Skipped=false on first call")
	}

	second, err := knowledge.ScaffoldRepoTopic(root, knowledge.RepoTopicGlossary, "wave")
	if err != nil {
		t.Fatalf("second ScaffoldRepoTopic: %v", err)
	}
	if !second.Skipped {
		t.Error("expected Skipped=true on second call")
	}
	if second.FilePath != first.FilePath {
		t.Errorf("file path changed between calls: %q vs %q", first.FilePath, second.FilePath)
	}

	// Verify original file is unchanged.
	entryAbs := filepath.Join(root, first.FilePath)
	content, err := os.ReadFile(entryAbs)
	if err != nil {
		t.Fatalf("read entry file after idempotent call: %v", err)
	}
	if !strings.Contains(string(content), "wave") {
		t.Errorf("entry file content changed after second call")
	}
}

func TestScaffoldRepoTopic_SecondEntrySkipsReadmeAndTemplate(t *testing.T) {
	root := mkTempRoot(t)

	first, err := knowledge.ScaffoldRepoTopic(root, knowledge.RepoTopicRunbook, "first-runbook")
	if err != nil {
		t.Fatalf("first ScaffoldRepoTopic: %v", err)
	}

	second, err := knowledge.ScaffoldRepoTopic(root, knowledge.RepoTopicRunbook, "second-runbook")
	if err != nil {
		t.Fatalf("second ScaffoldRepoTopic: %v", err)
	}
	if second.Skipped {
		t.Error("expected Skipped=false for a new slug in existing category")
	}

	// Only the entry file should be in FilesCreated (not README or _template again).
	if len(second.FilesCreated) != 1 {
		t.Errorf("expected 1 file created for second entry in existing category, got %d: %v", len(second.FilesCreated), second.FilesCreated)
	}
	if second.FilesCreated[0] != "second-runbook.md" {
		t.Errorf("expected second-runbook.md, got %q", second.FilesCreated[0])
	}
	_ = first
}

func TestIsValidRepoTopicType(t *testing.T) {
	valid := []knowledge.RepoTopicType{
		knowledge.RepoTopicArchitecture,
		knowledge.RepoTopicGlossary,
		knowledge.RepoTopicRunbook,
		knowledge.RepoTopicPostMortem,
	}
	for _, v := range valid {
		if !knowledge.IsValidRepoTopicType(v) {
			t.Errorf("expected %q to be valid", v)
		}
	}
	if knowledge.IsValidRepoTopicType("invalid") {
		t.Error("expected \"invalid\" to be invalid")
	}
}

func TestScaffold_EmitsKnowledgeScaffoldEvent(t *testing.T) {
	root := mkTempRoot(t)

	var buf strings.Builder
	_, err := knowledge.Scaffold(root, 123, "Test telemetry", nil, &buf)
	if err != nil {
		t.Fatalf("Scaffold: %v", err)
	}

	out := buf.String()
	if !strings.Contains(out, "[knowledge]") {
		t.Errorf("expected [knowledge] prefix in telemetry output, got: %q", out)
	}
	if !strings.Contains(out, "knowledge.scaffold") {
		t.Errorf("expected knowledge.scaffold event in output, got: %q", out)
	}
	if !strings.Contains(out, "issue=123") {
		t.Errorf("expected issue=123 in telemetry output, got: %q", out)
	}
}

func TestScaffoldWithConfig_EnabledTrue(t *testing.T) {
	root := mkTempRoot(t)

	result, err := knowledge.ScaffoldWithConfig(root, 500, "Config Enabled", []string{"Criterion A"}, true, true)
	if err != nil {
		t.Fatalf("ScaffoldWithConfig: %v", err)
	}
	if result.Skipped {
		t.Errorf("expected Skipped=false when knowledgeEnabled=true, got skip_reason=%q", result.SkipReason)
	}
	if result.SkipReason != "" {
		t.Errorf("expected empty SkipReason, got %q", result.SkipReason)
	}
	if len(result.FilesCreated) != 2 {
		t.Errorf("expected 2 files created, got %d", len(result.FilesCreated))
	}

	// Verify files exist on disk.
	prdAbs := filepath.Join(root, result.PRDPath)
	if _, err := os.Stat(prdAbs); err != nil {
		t.Errorf("PRD.md not found: %v", err)
	}
}

func TestScaffoldWithConfig_EnabledFalse_SkipsSilently(t *testing.T) {
	root := mkTempRoot(t)

	result, err := knowledge.ScaffoldWithConfig(root, 501, "Config Disabled", nil, false, true)
	if err != nil {
		t.Fatalf("ScaffoldWithConfig: %v", err)
	}
	if !result.Skipped {
		t.Error("expected Skipped=true when knowledgeEnabled=false")
	}
	if result.SkipReason != "knowledge.enabled=false in config" {
		t.Errorf("unexpected SkipReason: %q", result.SkipReason)
	}
	if result.KnowledgePath != "" {
		t.Errorf("expected empty KnowledgePath when skipped, got %q", result.KnowledgePath)
	}

	// Verify NO files were created.
	knowledgeDir := filepath.Join(root, ".nightgauge", "knowledge")
	if _, err := os.Stat(knowledgeDir); err == nil {
		t.Error("expected no knowledge directory to be created when disabled")
	}
}

func TestScaffoldWithConfig_IdempotentVsDisabled_DistinctSkipReasons(t *testing.T) {
	root := mkTempRoot(t)

	// First call — enabled, creates files.
	first, err := knowledge.ScaffoldWithConfig(root, 502, "Idempotent Test", nil, true, true)
	if err != nil {
		t.Fatalf("first ScaffoldWithConfig: %v", err)
	}
	if first.Skipped {
		t.Fatal("expected Skipped=false on first call")
	}

	// Second call — enabled, directory exists → idempotent skip (no SkipReason).
	second, err := knowledge.ScaffoldWithConfig(root, 502, "Idempotent Test", nil, true, true)
	if err != nil {
		t.Fatalf("second ScaffoldWithConfig: %v", err)
	}
	if !second.Skipped {
		t.Error("expected Skipped=true on second call (directory exists)")
	}
	if second.SkipReason != "" {
		t.Errorf("idempotent skip should have empty SkipReason, got %q", second.SkipReason)
	}

	// Third call — disabled → config skip (has SkipReason).
	third, err := knowledge.ScaffoldWithConfig(root, 503, "New Issue Disabled", nil, false, true)
	if err != nil {
		t.Fatalf("third ScaffoldWithConfig: %v", err)
	}
	if !third.Skipped {
		t.Error("expected Skipped=true when disabled")
	}
	if third.SkipReason == "" {
		t.Error("expected non-empty SkipReason when disabled")
	}

	// Confirm the two skip reasons are distinct.
	if second.SkipReason == third.SkipReason {
		t.Errorf("idempotent and disabled skips should have different SkipReason values; both got %q", second.SkipReason)
	}
}

// TestScaffold_FrontmatterContract pins the issue-tier half of the single
// frontmatter contract: PRD.md and decisions.md are no longer bare markdown.
func TestScaffold_FrontmatterContract(t *testing.T) {
	root := t.TempDir()

	res, err := knowledge.Scaffold(root, 4242, "Add photo upload", nil)
	if err != nil {
		t.Fatalf("Scaffold: %v", err)
	}

	for _, tc := range []struct {
		path     string
		wantType string
	}{
		{res.PRDPath, knowledge.TypePRD},
		{res.DecisionsPath, knowledge.TypeDecisions},
	} {
		data, err := os.ReadFile(filepath.Join(root, tc.path))
		if err != nil {
			t.Fatalf("read %s: %v", tc.path, err)
		}
		if !strings.HasPrefix(string(data), "---\n") {
			t.Errorf("%s does not open with a frontmatter block:\n%s", tc.path, string(data))
		}
		block, err := knowledge.ParseFrontmatter(string(data))
		if err != nil {
			t.Fatalf("parse %s: %v", tc.path, err)
		}
		if block == nil {
			t.Fatalf("%s carries no frontmatter", tc.path)
		}
		if block.Type != tc.wantType {
			t.Errorf("%s type = %q, want %q", tc.path, block.Type, tc.wantType)
		}
		if block.Generated == nil || block.Generated.By == "" || block.Generated.At == "" {
			t.Errorf("%s generated = %+v, want a populated by/at", tc.path, block.Generated)
		} else if !knowledge.ValidActor(block.Generated.By) {
			t.Errorf("%s generated.by = %q is not a valid actor", tc.path, block.Generated.By)
		}
		if block.Status != knowledge.StatusDraft {
			t.Errorf("%s status = %q, want %q", tc.path, block.Status, knowledge.StatusDraft)
		}
		// The body must be intact behind the block.
		if !strings.Contains(string(data), "# ") {
			t.Errorf("%s lost its body", tc.path)
		}
	}
}

// TestScaffoldRepoTopic_FrontmatterContract pins the repo-topic half: the
// templates carry `generated` in place of the deleted `created` field.
func TestScaffoldRepoTopic_FrontmatterContract(t *testing.T) {
	root := t.TempDir()

	for _, topic := range knowledge.ValidRepoTopicTypes {
		res, err := knowledge.ScaffoldRepoTopic(root, topic, "some-slug")
		if err != nil {
			t.Fatalf("ScaffoldRepoTopic(%s): %v", topic, err)
		}
		data, err := os.ReadFile(filepath.Join(root, res.FilePath))
		if err != nil {
			t.Fatalf("read %s: %v", res.FilePath, err)
		}
		if strings.Contains(string(data), "created:") {
			t.Errorf("%s still emits the deleted `created` field:\n%s", res.FilePath, string(data))
		}
		block, err := knowledge.ParseFrontmatter(string(data))
		if err != nil {
			t.Fatalf("parse %s: %v", res.FilePath, err)
		}
		if block == nil || block.Type != string(topic) {
			t.Errorf("%s type = %+v, want %q", res.FilePath, block, topic)
		}
		if block.Generated == nil || !knowledge.ValidActor(block.Generated.By) {
			t.Errorf("%s generated = %+v", res.FilePath, block.Generated)
		}
	}
}

// TestPruneEmpty_IgnoresFrontmatter guards the interaction the contract
// introduces: a scaffolded-but-untouched directory is still boilerplate, so
// frontmatter keys must not read as substance and keep it alive forever.
func TestPruneEmpty_IgnoresFrontmatter(t *testing.T) {
	root := t.TempDir()
	if _, err := knowledge.Scaffold(root, 4243, "Untouched entry", nil); err != nil {
		t.Fatalf("Scaffold: %v", err)
	}

	pruned, err := knowledge.PruneEmpty(root, true)
	if err != nil {
		t.Fatalf("PruneEmpty: %v", err)
	}
	if len(pruned) != 1 {
		t.Fatalf("expected the untouched scaffold to be prunable, got %v", pruned)
	}
}
