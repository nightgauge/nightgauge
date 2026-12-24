package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/nightgauge/nightgauge/internal/gittest"
)

const optedInIgnore = "/*\n!/config.yaml\n!/.gitignore\n!/knowledge/\n"

func writeIgnore(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestKnowledgeTracked_IgnoreRules(t *testing.T) {
	cases := []struct {
		name  string
		files map[string]string
		want  bool
	}{
		{"opted in", map[string]string{".nightgauge/.gitignore": optedInIgnore}, true},
		{"opted in, knowledge present", map[string]string{
			".nightgauge/.gitignore":                    optedInIgnore,
			".nightgauge/knowledge/features/1-x/PRD.md": "x"}, true},
		{"managed file without the line", map[string]string{".nightgauge/.gitignore": "/*\n!/.gitignore\n"}, false},
		{"no ignore file", nil, false},
		{"managed file that ignores nothing", map[string]string{".nightgauge/.gitignore": "# empty\n"}, false},
		{"managed file that only un-ignores", map[string]string{".nightgauge/.gitignore": "!*\n"}, false},
		{"root rules only", map[string]string{".gitignore": ".nightgauge/*\n!.nightgauge/knowledge/\n"}, false},
		{"root ignores all of .nightgauge", map[string]string{
			".gitignore": ".nightgauge/\n", ".nightgauge/.gitignore": optedInIgnore}, false},
		{"re-ignored by a later rule", map[string]string{
			".nightgauge/.gitignore": optedInIgnore + "/knowledge/*\n"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := gittest.InitRepo(t, t.TempDir(), "-q", "-b", "main")
			for rel, content := range tc.files {
				writeIgnore(t, repo, rel, content)
			}
			if got := KnowledgeTracked(repo); got != tc.want {
				t.Errorf("KnowledgeTracked = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestKnowledgeTracked_Subdirectory(t *testing.T) {
	repo := gittest.InitRepo(t, t.TempDir(), "-q", "-b", "main")
	writeIgnore(t, repo, ".nightgauge/.gitignore", optedInIgnore)
	sub := filepath.Join(repo, "a", "b")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if !KnowledgeTracked(sub) {
		t.Error("a subdirectory must answer for its checkout")
	}
}

func TestKnowledgeTracked_OutsideGitIsDefault(t *testing.T) {
	plain := t.TempDir()
	writeIgnore(t, plain, ".nightgauge/.gitignore", optedInIgnore)
	for _, dir := range []string{plain, filepath.Join(plain, "missing"), ""} {
		if KnowledgeTracked(dir) {
			t.Errorf("KnowledgeTracked(%q) = true, want false", dir)
		}
	}
}

func TestKnowledgeTracked_GitFailureIsDefault(t *testing.T) {
	repo := gittest.InitRepo(t, t.TempDir(), "-q", "-b", "main")
	writeIgnore(t, repo, ".nightgauge/.gitignore", optedInIgnore)
	if !KnowledgeTracked(repo) {
		t.Fatal("fixture must be opted in while git works")
	}

	// rev-parse answers and check-ignore fails.
	bin := t.TempDir()
	script := "#!/bin/sh\n[ \"$1\" = rev-parse ] && { echo '" + repo + "'; exit 0; }\nexit 128\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	if KnowledgeTracked(repo) {
		t.Error("a failing check-ignore must answer false")
	}
	t.Setenv("PATH", t.TempDir())
	if KnowledgeTracked(repo) {
		t.Error("a missing git must answer false")
	}
}

func TestKnowledgeTracked_WorktreeAnswersForItself(t *testing.T) {
	repo := gittest.InitRepo(t, t.TempDir(), "-q", "-b", "main")
	gittest.InitialCommit(t, repo)
	wt := filepath.Join(t.TempDir(), "wt")
	gittest.Run(t, repo, "worktree", "add", "-q", "-b", "feat/1-x", wt)

	writeIgnore(t, repo, ".nightgauge/.gitignore", optedInIgnore)
	if !KnowledgeTracked(repo) || KnowledgeTracked(wt) {
		t.Errorf("main = %v, worktree = %v; want true, false", KnowledgeTracked(repo), KnowledgeTracked(wt))
	}
}
