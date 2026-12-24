package execution

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/nightgauge/nightgauge/internal/gittest"
)

// #2194: a run's knowledge base is the MAIN checkout's, whether the manager
// was launched at the main checkout or inside a pipeline worktree.
func TestRunKnowledgeDir_ResolvesMainCheckoutFromWorktree(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	main := filepath.Join(base, "repo")
	if err := os.MkdirAll(main, 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, main, "init", "-b", "main")
	gittest.Run(t, main, "config", "user.email", "t@t")
	gittest.Run(t, main, "config", "user.name", "t")
	if err := os.WriteFile(filepath.Join(main, "f"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, main, "add", ".")
	gittest.Run(t, main, "commit", "-m", "i")
	wt := filepath.Join(main, ".nightgauge", "worktrees", "issue-1")
	gittest.Run(t, main, "worktree", "add", wt, "-b", "feat/1-x")

	want := filepath.Join(main, ".nightgauge", "knowledge")
	for name, got := range map[string]string{
		"main workspace root":     runKnowledgeDir(main, wt),
		"worktree workspace root": runKnowledgeDir(wt, wt),
		"no workspace root":       runKnowledgeDir("", wt),
	} {
		if got != want {
			t.Errorf("%s: runKnowledgeDir = %q, want %q", name, got, want)
		}
	}
}

// #4276: the run's worktree decides. One that commits its knowledge base keeps
// its own; one that does not is a default repository, whatever main says.
func TestRunKnowledgeDir_FollowsTheWorktreesOwnRules(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		mainTracked, worktreeTracked bool
	}{
		{"both opted in", true, true},
		{"only main opted in", true, false},
		{"only the worktree opted in", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			main := filepath.Join(base, "repo")
			if err := os.Mkdir(main, 0o755); err != nil {
				t.Fatal(err)
			}
			gittest.InitRepo(t, main, "-q", "-b", "main")
			gittest.SetConfig(t, main, "user.email", "t@t", "user.name", "t", "commit.gpgsign", "false")
			gittest.Run(t, main, "commit", "-q", "--allow-empty", "-m", "i")
			wt := filepath.Join(base, "issue-1")
			gittest.Run(t, main, "worktree", "add", "-q", wt, "-b", "feat/1-x")
			for dir, tracked := range map[string]bool{main: tc.mainTracked, wt: tc.worktreeTracked} {
				if !tracked {
					continue
				}
				if err := os.MkdirAll(filepath.Join(dir, ".nightgauge"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, ".nightgauge", ".gitignore"),
					[]byte("/*\n!/knowledge/\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			want := filepath.Join(main, ".nightgauge", "knowledge")
			if tc.worktreeTracked {
				want = filepath.Join(wt, ".nightgauge", "knowledge")
			}
			for _, workspaceRoot := range []string{main, wt, ""} {
				if got := runKnowledgeDir(workspaceRoot, wt); got != want {
					t.Errorf("runKnowledgeDir(%q, worktree) = %q, want %q", workspaceRoot, got, want)
				}
			}
		})
	}
}
