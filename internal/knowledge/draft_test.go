package knowledge_test

import (
	"io/fs"
	"log"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/gittest"
	"github.com/nightgauge/nightgauge/internal/knowledge"
	"github.com/nightgauge/nightgauge/internal/layout"
)

type files = map[string]string

// draftRepo is a repository with one commit and a linked worktree.
func draftRepo(t *testing.T) (primary, worktree string) {
	t.Helper()
	primary = filepath.Join(mkTempRoot(t), "repo")
	if err := os.Mkdir(primary, 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.InitRepo(t, primary, "-q", "-b", "main")
	gittest.SetConfig(t, primary, "user.email", "test@test", "user.name", "test")
	put(t, primary, files{"README": "hi\n"})
	gittest.Run(t, primary, "add", "-A")
	gittest.Run(t, primary, "commit", "-q", "-m", "initial")
	return primary, addWorktree(t, primary, "one")
}

func addWorktree(t *testing.T, primary, name string) string {
	t.Helper()
	dir := filepath.Join(filepath.Dir(primary), name)
	gittest.Run(t, primary, "worktree", "add", "-q", dir, "-b", name)
	return dir
}

func put(t *testing.T, root string, content files) {
	t.Helper()
	for name, body := range content {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// tree reads every file under dir; an absent dir is empty. A directory without
// entries is listed with a trailing slash, so a leftover one is noticed.
func tree(t *testing.T, dir string) files {
	t.Helper()
	got := files{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if entries, err := os.ReadDir(path); err == nil && len(entries) == 0 {
				got[rel+"/"] = ""
			}
			return nil
		}
		data, err := os.ReadFile(path)
		got[rel] = string(data)
		return err
	})
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return got
}

func kb(root string) string { return filepath.Join(root, ".nightgauge", "knowledge") }

func savedDrafts(t *testing.T, primary string) string {
	t.Helper()
	dir, err := layout.PipelineStateDir(primary)
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, "knowledge-drafts")
}

func wantTree(t *testing.T, what, dir string, want files) {
	t.Helper()
	if got := tree(t, dir); !maps.Equal(got, want) {
		t.Errorf("%s = %q, want %q", what, got, want)
	}
}

func carry(t *testing.T, primary, worktree string) {
	t.Helper()
	if err := knowledge.CarryDraft(primary, worktree, 42); err != nil {
		t.Fatalf("CarryDraft: %v", err)
	}
}

func TestCarryDraft_MovesOnlyTheIssuesUntrackedFiles(t *testing.T) {
	primary, wt := draftRepo(t)
	put(t, kb(primary), files{
		"features/42-t/tracked.md": "tracked",
		"features/7-done/PRD.md":   "tracked",
	})
	gittest.Run(t, primary, "add", "-A")
	gittest.Run(t, primary, "commit", "-q", "-m", "knowledge")
	put(t, kb(primary), files{
		"features/42-t/tracked.md":     "tracked, edited",
		"features/42-t/PRD.md":         "draft",
		"features/42-t/notes/deep.md":  "deep",
		"features/420-other/PRD.md":    "other",
		"features/7-done/decisions.md": "other",
		"product/42-topic.md":          "topic",
	})
	link := filepath.Join(kb(primary), "features", "42-t", "link.md")
	if err := os.Symlink(filepath.Join(primary, "README"), link); err != nil {
		t.Fatal(err)
	}

	carry(t, primary, wt)

	draft := files{"features/42-t/PRD.md": "draft", "features/42-t/notes/deep.md": "deep"}
	wantTree(t, "worktree", kb(wt), draft)
	wantTree(t, "saved copy", filepath.Join(savedDrafts(t, primary), "42", "1"), draft)
	wantTree(t, "primary checkout", kb(primary), files{
		"features/42-t/tracked.md":     "tracked, edited",
		"features/42-t/link.md":        "hi\n",
		"features/420-other/PRD.md":    "other",
		"features/7-done/PRD.md":       "tracked",
		"features/7-done/decisions.md": "other",
		"product/42-topic.md":          "topic",
	})
}

func TestCarryDraft_IgnoredDraftIsCarriedAndItsDirectoryRemoved(t *testing.T) {
	primary, wt := draftRepo(t)
	put(t, primary, files{".nightgauge/.gitignore": "/*\n"})
	put(t, kb(primary), files{"features/42-t/PRD.md": "draft"})
	carry(t, primary, wt)
	wantTree(t, "worktree", kb(wt), files{"features/42-t/PRD.md": "draft"})
	wantTree(t, "primary checkout", kb(primary), files{"features/": ""})
}

func TestCarryDraft_KeepsWorktreeFilesAndDirectory(t *testing.T) {
	primary, wt := draftRepo(t)
	put(t, kb(wt), files{"features/42-old/PRD.md": "run"})
	put(t, kb(primary), files{"features/42-new/PRD.md": "draft", "features/42-new/decisions.md": "draft"})
	var logs strings.Builder
	old := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(old) })
	carry(t, primary, wt)
	if got := logs.String(); strings.Count(got, "not used") != 1 || !strings.Contains(got, "PRD.md") {
		t.Errorf("log = %q, want the unused PRD.md named once", got)
	}
	logs.Reset()
	carry(t, primary, wt)
	if logs.Len() != 0 {
		t.Errorf("a retry without a new draft logged %q", logs.String())
	}
	wantTree(t, "worktree", kb(wt), files{"features/42-old/PRD.md": "run", "features/42-old/decisions.md": "draft"})
	wantTree(t, "saved copy", filepath.Join(savedDrafts(t, primary), "42", "1"),
		files{"features/42-new/PRD.md": "draft", "features/42-new/decisions.md": "draft"})
}

func TestCarryDraft_SeveralDirectoriesEndInOneFreshestFirst(t *testing.T) {
	primary, wt := draftRepo(t)
	put(t, kb(primary), files{
		"features/42-z-stale/PRD.md":     "stale",
		"features/42-z-stale/only-in.md": "stale only",
		"epics/42-a-fresh/PRD.md":        "fresh",
	})
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(kb(primary), "features/42-z-stale/PRD.md"), old, old); err != nil {
		t.Fatal(err)
	}
	carry(t, primary, wt)
	wantTree(t, "worktree", kb(wt), files{
		"features/42-a-fresh/PRD.md": "fresh", "features/42-a-fresh/only-in.md": "stale only",
	})
}

// generated.at outranks the modification time.
func TestCarryDraft_FrontmatterDecidesTheFreshestDirectory(t *testing.T) {
	primary, wt := draftRepo(t)
	stamped := func(at string) string { return "---\ntype: prd\ngenerated:\n  by: x\n  at: \"" + at + "\"\n---\n" }
	current, stale := stamped("2026-12-02T00:00:00Z"), stamped("2026-12-01T00:00:00Z")
	put(t, kb(primary), files{"features/42-a/PRD.md": current, "features/42-b/PRD.md": stale})
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(kb(primary), "features/42-a/PRD.md"), old, old); err != nil {
		t.Fatal(err)
	}
	carry(t, primary, wt)
	wantTree(t, "worktree", kb(wt), files{"features/42-a/PRD.md": current})
}

func TestCarryDraft_RetryAndSecondDraftUseSavedCopies(t *testing.T) {
	primary, wt := draftRepo(t)
	put(t, kb(primary), files{"features/42-t/PRD.md": "first", "features/42-t/decisions.md": "first"})
	carry(t, primary, wt)

	second := addWorktree(t, primary, "two")
	carry(t, primary, second)
	wantTree(t, "retry worktree", kb(second), files{"features/42-t/PRD.md": "first", "features/42-t/decisions.md": "first"})
	if _, err := os.Stat(filepath.Join(savedDrafts(t, primary), "42", "2")); !os.IsNotExist(err) {
		t.Errorf("a retry without a new draft saved a generation: %v", err)
	}

	put(t, kb(primary), files{"features/42-t/PRD.md": "second"})
	third := addWorktree(t, primary, "three")
	carry(t, primary, third)
	wantTree(t, "worktree after a second draft", kb(third),
		files{"features/42-t/PRD.md": "second", "features/42-t/decisions.md": "first"})
	wantTree(t, "saved copies", filepath.Join(savedDrafts(t, primary), "42"), files{
		"1/features/42-t/PRD.md": "first", "1/features/42-t/decisions.md": "first",
		"2/features/42-t/PRD.md": "second",
	})
}

// The obstacles are not permissions, so they hold for root too.
func TestCarryDraft_FailureKeepsEveryOriginal(t *testing.T) {
	draft := files{"features/42-t/PRD.md": "draft", "features/42-t/notes/deep.md": "deep"}
	for _, tc := range []struct {
		name  string
		block func(t *testing.T, primary, wt string)
	}{
		{"save", func(t *testing.T, primary, _ string) {
			// Refused for writing, yet readable, so that the copy step alone
			// would succeed and only the failed save protects the originals.
			dir := savedDrafts(t, primary)
			if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(t.TempDir(), dir); err != nil {
				t.Fatal(err)
			}
		}},
		{"copy", func(t *testing.T, _, wt string) {
			put(t, kb(wt), files{"features/42-t/notes": "in the way"})
		}},
		{"find", func(t *testing.T, primary, _ string) {
			if err := os.WriteFile(filepath.Join(primary, ".git", "index"), []byte("broken"), 0o644); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			primary, wt := draftRepo(t)
			put(t, kb(primary), draft)
			tc.block(t, primary, wt)
			if err := knowledge.CarryDraft(primary, wt, 42); err == nil {
				t.Error("CarryDraft = nil, want an error")
			}
			wantTree(t, "primary checkout", kb(primary), draft)
		})
	}
}

func TestCarryDraft_NothingToDo(t *testing.T) {
	primary, wt := draftRepo(t)
	carry(t, primary, wt)
	wantTree(t, "worktree", kb(wt), files{})

	// The same checkout twice must not save and then delete its own draft.
	put(t, kb(primary), files{"features/42-t/PRD.md": "draft"})
	carry(t, primary, primary)
	wantTree(t, "primary checkout", kb(primary), files{"features/42-t/PRD.md": "draft"})
}
