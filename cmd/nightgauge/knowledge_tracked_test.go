package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/nightgauge/nightgauge/internal/gittest"
)

func runKnowledgeTracked(t *testing.T, args ...string) (workdir string, tracked bool) {
	t.Helper()
	var out bytes.Buffer
	cmd := knowledgeCmd()
	cmd.SetOut(&out)
	cmd.SetArgs(append([]string{"tracked"}, args...))
	if err := cmd.Execute(); err != nil {
		t.Fatalf("knowledge tracked must succeed for both answers: %v", err)
	}
	var got struct {
		Workdir *string `json:"workdir"`
		Tracked *bool   `json:"tracked"`
	}
	if err := json.Unmarshal(out.Bytes(), &got); err != nil || got.Workdir == nil || got.Tracked == nil {
		t.Fatalf("bad JSON %q: %v", out.String(), err)
	}
	return *got.Workdir, *got.Tracked
}

func TestKnowledgeTracked_BothAnswers(t *testing.T) {
	repo := gittest.InitRepo(t, t.TempDir(), "-q", "-b", "main")
	if dir, tracked := runKnowledgeTracked(t, "--workdir", repo); tracked || dir != repo {
		t.Errorf("default repository: workdir=%q tracked=%v", dir, tracked)
	}
	if err := os.MkdirAll(filepath.Join(repo, ".nightgauge"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".nightgauge", ".gitignore"), []byte("/*\n!/knowledge/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, tracked := runKnowledgeTracked(t, "--workdir", repo); !tracked {
		t.Error("opted-in repository answered false")
	}
	t.Chdir(repo)
	if dir, tracked := runKnowledgeTracked(t); !tracked || !filepath.IsAbs(dir) {
		t.Errorf("default workdir: workdir=%q tracked=%v", dir, tracked)
	}
	if _, tracked := runKnowledgeTracked(t, "--workdir", t.TempDir()); tracked {
		t.Error("a directory outside git answered true")
	}
}
