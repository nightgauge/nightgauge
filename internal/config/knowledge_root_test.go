package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/nightgauge/nightgauge/internal/gittest"
)

func optInKnowledge(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, ".nightgauge"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".nightgauge", ".gitignore"),
		[]byte("/*\n!/knowledge/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// knowledgeCheckouts returns a main checkout and two linked worktrees of it,
// outside its directory. None of them is opted in.
func knowledgeCheckouts(t *testing.T) (main, wt, other string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	main = filepath.Join(base, "repo")
	if err := os.Mkdir(main, 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.InitRepo(t, main, "-q", "-b", "main")
	gittest.SetConfig(t, main, "user.email", "test@test", "user.name", "test", "commit.gpgsign", "false")
	gittest.Run(t, main, "commit", "-q", "--allow-empty", "-m", "initial")
	wt, other = filepath.Join(base, "wt"), filepath.Join(base, "other")
	gittest.Run(t, main, "worktree", "add", "-q", wt, "-b", "feat/1-x")
	gittest.Run(t, main, "worktree", "add", "-q", other, "-b", "feat/2-y")
	return main, wt, other
}

// The run's worktree decides where its knowledge base is, whatever the main
// checkout says (#4276).
func TestKnowledgeRoot_TheWorktreeDecides(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		mainTracked, worktreeTracked bool
	}{
		{"neither opted in", false, false},
		{"both opted in", true, true},
		{"only main opted in", true, false},
		{"only the worktree opted in", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			main, wt, _ := knowledgeCheckouts(t)
			if tc.mainTracked {
				optInKnowledge(t, main)
			}
			want := main
			if tc.worktreeTracked {
				optInKnowledge(t, wt)
				want = wt
			}
			sub := filepath.Join(wt, "a", "b")
			if err := os.MkdirAll(sub, 0o755); err != nil {
				t.Fatal(err)
			}

			for name, got := range map[string]string{
				"KnowledgeRoot(worktree)":              KnowledgeRoot(wt),
				"KnowledgeRoot(subdirectory)":          KnowledgeRoot(sub),
				"RunKnowledgeRoot(main, worktree)":     RunKnowledgeRoot(main, wt),
				"RunKnowledgeRoot(worktree twice)":     RunKnowledgeRoot(wt, wt),
				"RunKnowledgeRoot(no workspace)":       RunKnowledgeRoot("", wt),
				"RunKnowledgeRoot(no worktree)":        RunKnowledgeRoot(wt, ""),
				"RunKnowledgeRoot(main, subdirectory)": RunKnowledgeRoot(main, sub),
			} {
				if got != want {
					t.Errorf("%s = %q, want %q", name, got, want)
				}
			}
			wantDir := filepath.Join(want, ".nightgauge", "knowledge")
			if got := RunKnowledgeDir(main, wt); got != wantDir {
				t.Errorf("RunKnowledgeDir = %q, want %q", got, wantDir)
			}
			if got := KnowledgeRoot(main); got != main {
				t.Errorf("KnowledgeRoot(main) = %q, want %q", got, main)
			}
		})
	}
}

// The workspace root can be another, opted-in worktree. Its opt-in must not
// pull a default run's knowledge into it.
func TestRunKnowledgeRoot_IgnoresTheWorkspaceRootsOwnOptIn(t *testing.T) {
	main, wt, other := knowledgeCheckouts(t)
	optInKnowledge(t, other)
	if got := RunKnowledgeRoot(other, wt); got != main {
		t.Errorf("RunKnowledgeRoot = %q, want the main checkout %q", got, main)
	}
}

func TestKnowledgeRoot_OutsideGit(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(dir))
	optInKnowledge(t, dir)
	if got := KnowledgeRoot(dir); got != dir {
		t.Errorf("KnowledgeRoot = %q, want %q unchanged", got, dir)
	}
	if got := RunKnowledgeRoot(dir, filepath.Join(dir, "gone")); got != dir {
		t.Errorf("RunKnowledgeRoot = %q, want the workspace root %q", got, dir)
	}
	if got := RunKnowledgeDir("", ""); got != "" {
		t.Errorf("RunKnowledgeDir of nothing = %q, want empty", got)
	}
}
