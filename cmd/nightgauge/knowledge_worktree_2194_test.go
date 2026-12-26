package main

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/knowledge/telemetry"
)

// captureKBStdout runs fn with os.Stdout redirected and returns what it wrote.
func captureKBStdout(t *testing.T, fn func() error) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	orig := os.Stdout
	os.Stdout = w
	runErr := fn()
	os.Stdout = orig
	_ = w.Close()
	out, _ := io.ReadAll(r)
	if runErr != nil {
		t.Fatalf("command: %v", runErr)
	}
	return string(out)
}

// #2194: `knowledge scaffold --json` run from a pipeline worktree reports an
// ABSOLUTE knowledge_path into the main checkout. The deferred-scaffold path
// in feature-planning reads that value from the worktree cwd; a relative one
// named the worktree's own gitignored tree, so writes through it vanished.
func TestKnowledgeScaffoldCmd_JSONPathIsAbsoluteMainCheckout(t *testing.T) {
	root, wt := scaffoldWorktreeFixture(t)
	cmd := knowledgeScaffoldCmd()
	cmd.SetArgs([]string{
		"--issue-number", "2194", "--title", "kb from worktrees",
		"--workdir", wt, "--knowledge-enabled", "true", "--workspace-scoped", "false", "--json",
	})
	out := captureKBStdout(t, cmd.Execute)
	var res struct {
		KnowledgePath string `json:"knowledge_path"`
		PRDPath       string `json:"prd_path"`
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("decode %q: %v", out, err)
	}
	want := filepath.Join(root, ".nightgauge", "knowledge", "features")
	if !filepath.IsAbs(res.KnowledgePath) || !strings.HasPrefix(res.KnowledgePath, want+string(filepath.Separator)) {
		t.Fatalf("knowledge_path = %q, want absolute under %s", res.KnowledgePath, want)
	}
	if _, err := os.Stat(res.PRDPath); err != nil {
		t.Errorf("prd_path %q does not resolve from any cwd: %v", res.PRDPath, err)
	}
}

// #2194: a lessons/outcome write (retro's record-outcome) run from the
// worktree lands in the main checkout's knowledge base, so removing the
// worktree loses nothing.
func TestKnowledgeRecordOutcomeCmd_FromWorktreeWritesMainCheckout(t *testing.T) {
	root, wt := scaffoldWorktreeFixture(t)
	scaffold := knowledgeScaffoldCmd()
	scaffold.SetArgs([]string{
		"--issue-number", "2194", "--title", "kb from worktrees",
		"--workdir", wt, "--knowledge-enabled", "true", "--workspace-scoped", "false",
	})
	scaffold.SetOut(io.Discard)
	_ = captureKBStdout(t, scaffold.Execute)

	rec := knowledgeRecordOutcomeCmd()
	rec.SetArgs([]string{
		"--issue", "2194", "--status", "complete", "--workdir", wt,
		"--lessons-learned", "resolve the KB from git's common dir",
	})
	rec.SetOut(io.Discard)
	_ = captureKBStdout(t, rec.Execute)

	dirs, _ := filepath.Glob(filepath.Join(root, ".nightgauge", "knowledge", "features", "2194-*"))
	if len(dirs) != 1 {
		t.Fatalf("main checkout KB dirs = %v, want one", dirs)
	}
	data, err := os.ReadFile(filepath.Join(dirs[0], "decisions.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "resolve the KB from git's common dir") {
		t.Errorf("outcome not in the main checkout's decisions.md:\n%s", data)
	}
	if _, err := os.Stat(filepath.Join(wt, ".nightgauge", "knowledge")); err == nil {
		t.Errorf("a knowledge base was written inside the worktree")
	}
}

// #4276: in an opted-in worktree the verbs read and write the worktree's own
// knowledge base, while siblings, the workspace root and telemetry stay with
// the primary checkout.
func TestKnowledgeVerbs_FromAnOptedInWorktree(t *testing.T) {
	root, wt := scaffoldWorktreeFixture(t)
	t.Setenv("NIGHTGAUGE_CACHE_HOME", t.TempDir())
	writeIndexFixtureFile(t, filepath.Join(wt, ".nightgauge", ".gitignore"), "/*\n!/knowledge/\n")
	// Only the primary checkout has the config that turns telemetry on.
	writeIndexFixtureFile(t, filepath.Join(root, ".nightgauge", "config.yaml"),
		"owner: nightgauge\nrepo: nightgauge\nknowledge:\n  enabled: true\n  telemetry:\n    enabled: true\n")
	writeIndexFixtureFile(t, filepath.Join(root, ".vscode", "nightgauge-workspace.yaml"),
		"repositories:\n  - name: sibling\n    path: ../sibling\n")
	writeIndexFixtureFile(t, filepath.Join(filepath.Dir(root), "sibling", ".nightgauge", "knowledge",
		"features", "7-x", "PRD.md"), "# PRD: sibling\n\nzebracorn in the sibling\n")
	writeIndexFixtureFile(t, filepath.Join(root, ".nightgauge", "knowledge", "product", "positioning.md"),
		"# Positioning\n\nzebracorn in the workspace\n")

	run := func(t *testing.T, what string, exec func() error) string {
		t.Helper()
		before := knowledgeEventCount(t, root)
		out := captureKBStdout(t, exec)
		if after := knowledgeEventCount(t, root); after != before+1 {
			t.Errorf("%s: the clone's events file went from %d to %d lines, want one more", what, before, after)
		}
		return out
	}

	scaffold := knowledgeScaffoldCmd()
	scaffold.SetArgs([]string{"--issue-number", "4276", "--title", "own knowledge base",
		"--workdir", wt, "--json"})
	var res struct {
		KnowledgePath string `json:"knowledge_path"`
	}
	out := run(t, "scaffold", scaffold.Execute)
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("decode %q: %v", out, err)
	}
	features := filepath.Join(wt, ".nightgauge", "knowledge", "features")
	if filepath.Dir(res.KnowledgePath) != features {
		t.Fatalf("knowledge_path = %q, want it in %s", res.KnowledgePath, features)
	}

	record := knowledgeRecordOutcomeCmd()
	record.SetArgs([]string{"--issue", "4276", "--status", "complete", "--workdir", wt,
		"--lessons-learned", "zebracorn in the worktree"})
	captureKBStdout(t, record.Execute)

	decisions := filepath.Join(res.KnowledgePath, "decisions.md")
	stamp := knowledgeStampCmd()
	stamp.SetArgs([]string{"features/" + filepath.Base(res.KnowledgePath) + "/decisions.md",
		"--verified-by", "human:octocat", "--workdir", wt})
	run(t, "stamp", stamp.Execute)
	data, err := os.ReadFile(decisions)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"zebracorn in the worktree", "human:octocat"} {
		if !strings.Contains(string(data), want) {
			t.Errorf("%q not in the worktree's decisions.md:\n%s", want, data)
		}
	}
	if dirs, _ := filepath.Glob(filepath.Join(root, ".nightgauge", "knowledge", "features", "4276-*")); len(dirs) != 0 {
		t.Errorf("the primary checkout got %v", dirs)
	}

	// Twice: the second answer comes from the recall cache.
	for _, pass := range []string{"scan", "cache"} {
		recall := knowledgeRecallCmd()
		recall.SetArgs([]string{"zebracorn", "--workdir", wt, "--json"})
		var got struct {
			Hits []struct {
				Path    string `json:"path"`
				Kind    string `json:"kind"`
				Snippet string `json:"snippet"`
			} `json:"hits"`
		}
		out := run(t, "recall", recall.Execute)
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatalf("decode %q: %v", out, err)
		}
		found := map[string]string{}
		for _, h := range got.Hits {
			if h.Snippet == "" {
				t.Errorf("%s: no snippet for %s", pass, h.Path)
			}
			found[h.Kind] = filepath.Join(wt, h.Path)
		}
		for kind, want := range map[string]string{
			"issue":      decisions,
			"repo-topic": filepath.Join(filepath.Dir(root), "sibling", ".nightgauge", "knowledge", "features", "7-x", "PRD.md"),
			"workspace":  filepath.Join(root, ".nightgauge", "knowledge", "product", "positioning.md"),
		} {
			if found[kind] != want {
				t.Errorf("%s: %s hit = %q, want %q", pass, kind, found[kind], want)
			}
		}
	}
}

// The workspace root is found from the primary checkout even when an opted-in
// worktree carries its own copy of the manifest (#4276).
func TestKnowledgeWorkspaceVerbs_FromAnOptedInWorktree(t *testing.T) {
	root, wt := scaffoldWorktreeFixture(t)
	writeIndexFixtureFile(t, filepath.Join(wt, ".nightgauge", ".gitignore"), "/*\n!/knowledge/\n")
	for _, dir := range []string{root, wt} {
		writeIndexFixtureFile(t, filepath.Join(dir, ".vscode", "nightgauge-workspace.yaml"), "repositories: []\n")
	}

	initTree := knowledgeWorkspaceInitCmd()
	initTree.SetArgs([]string{"--workdir", wt})
	captureKBStdout(t, initTree.Execute)
	create := knowledgeWorkspaceCreateCmd()
	create.SetArgs([]string{"architecture", "from-worktree", "--workdir", wt})
	captureKBStdout(t, create.Execute)

	for _, category := range []string{"product", "cross-repo", "architecture"} {
		if _, err := os.Stat(filepath.Join(root, ".nightgauge", "knowledge", category)); err != nil {
			t.Errorf("not in the primary checkout: %v", err)
		}
	}
	if found, _ := filepath.Glob(filepath.Join(root, ".nightgauge", "knowledge", "architecture", "from-worktree*")); len(found) != 1 {
		t.Errorf("workspace-create entry in the primary checkout = %v, want one", found)
	}
	if _, err := os.Stat(filepath.Join(wt, ".nightgauge", "knowledge")); err == nil {
		t.Error("the worktree got a workspace tree")
	}
}

func knowledgeEventCount(t *testing.T, root string) int {
	t.Helper()
	path, err := telemetry.Path(root)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return strings.Count(string(data), "\n")
}
