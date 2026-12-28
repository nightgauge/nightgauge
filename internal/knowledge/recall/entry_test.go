package recall

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolveEntry(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(base, "repo")
	kb := filepath.Join(root, ".nightgauge", "knowledge")
	writeEntry(t, root, "product/x.md", "entry\n")
	writeEntry(t, root, "product/index.md", "navigation\n")
	writeEntry(t, root, "product/x.txt", "text\n")
	writeFile(t, filepath.Join(root, "product", "x.md"), "a repository file with an entry's id\n")
	writeFile(t, filepath.Join(root, "docs", "y.md"), "not an entry\n")
	sib := filepath.Join(base, "sib", ".nightgauge", "knowledge", "deep", "er", "s.md")
	writeFile(t, sib, "sibling\n")
	writeFile(t, filepath.Join(base, "stranger", ".nightgauge", "knowledge", "s.md"), "not in the workspace\n")
	writeFile(t, filepath.Join(root, ".vscode", "nightgauge-workspace.yaml"), "repositories:\n  - name: sib\n    path: ../sib\n")
	if err := os.Symlink(filepath.Join(root, "docs", "y.md"), filepath.Join(kb, "product", "out.md")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Symlink("index.md", filepath.Join(kb, "product", "nav.md")); err != nil {
		t.Fatal(err)
	}

	own := filepath.Join(kb, "product", "x.md")
	const sibID = "../sib/.nightgauge/knowledge/deep/er/s.md"
	for id, want := range map[string]Entry{
		"product/x.md":                       {ID: "product/x.md", Path: own, RelPath: ".nightgauge/knowledge/product/x.md"},
		".nightgauge/knowledge/product/x.md": {ID: "product/x.md", Path: own, RelPath: ".nightgauge/knowledge/product/x.md"},
		own:                                  {ID: "product/x.md", Path: own, RelPath: ".nightgauge/knowledge/product/x.md"},
		sibID:                                {ID: sibID, Path: sib, RelPath: sibID},
		sib:                                  {ID: sibID, Path: sib, RelPath: sibID},
	} {
		if got, err := ResolveEntry(root, id); err != nil || got != want {
			t.Errorf("ResolveEntry(%q) = %+v, %v; want %+v", id, got, err, want)
		}
	}

	// From a worktree-like checkout nested in root, an id that climbs names root's
	// entry, not the nested checkout's own entry of the same name.
	nested := filepath.Join(root, "a", "b")
	writeEntry(t, nested, "product/x.md", "nested\n")
	if got, err := ResolveEntry(nested, "../../.nightgauge/knowledge/product/x.md"); err == nil {
		t.Errorf("a climbing id resolved to %+v, but root is not a knowledge base of the nested directory", got)
	}

	for id, want := range map[string]error{
		"":                                       ErrNoEntry,
		"product/none.md":                        ErrNoEntry,
		".nightgauge/knowledge/product":          ErrNoEntry,
		"product/index.md":                       ErrNoEntry,
		"product/nav.md":                         ErrNoEntry,
		"product/x.txt":                          ErrNoEntry,
		"product/x.md\x00":                       ErrNoEntry,
		"docs/y.md":                              ErrOutsideKnowledgeBase,
		"product/out.md":                         ErrOutsideKnowledgeBase,
		"../repo/docs/y.md":                      ErrOutsideKnowledgeBase,
		"../stranger/.nightgauge/knowledge/s.md": ErrOutsideKnowledgeBase,
		filepath.Join(root, "docs", "y.md"):      ErrOutsideKnowledgeBase,
	} {
		if got, err := ResolveEntry(root, id); !errors.Is(err, want) {
			t.Errorf("ResolveEntry(%q) = %+v, %v; want %v", id, got, err, want)
		}
	}
}

// t.TempDir is under /var on macOS, a symlink to /private/var, so the two
// spellings of one absolute path must give one id.
func TestResolveEntry_AbsolutePathThroughASymlinkedRoot(t *testing.T) {
	real := t.TempDir()
	writeEntry(t, real, "product/x.md", "entry\n")
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	got, err := ResolveEntry(link, filepath.Join(real, ".nightgauge", "knowledge", "product", "x.md"))
	if err != nil || got.ID != "product/x.md" {
		t.Errorf("got %+v, %v", got, err)
	}
}

// Without the workspace config no sibling is known, so the refusal says why, and
// without the absolute path of the file it could not read.
func TestResolveEntry_SaysWhenSiblingsAreUnknown(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "repo")
	writeEntry(t, filepath.Join(base, "sib"), "s.md", "sibling\n")
	if err := os.MkdirAll(filepath.Join(root, ".vscode", "nightgauge-workspace.yaml"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := ResolveEntry(root, "../sib/.nightgauge/knowledge/s.md")
	if !errors.Is(err, ErrOutsideKnowledgeBase) || !strings.Contains(err.Error(), "sibling repositories are unknown") ||
		strings.Contains(err.Error(), base) {
		t.Errorf("err = %v", err)
	}
}

func TestEntry_ErrorsKeepTheCauseAndNotThePath(t *testing.T) {
	root := t.TempDir()
	writeEntry(t, root, "product/x.md", "entry\n")
	_, err := ResolveEntry(root, "product/x.md/y.md") // ENOTDIR, not "does not exist"
	if !errors.Is(err, ErrNoEntry) || !strings.Contains(err.Error(), "(") || strings.Contains(err.Error(), root) {
		t.Errorf("err = %v", err)
	}
	_, err = Entry{ID: "a.md", Path: filepath.Join(root, "none.md")}.Read()
	if err == nil || strings.Contains(err.Error(), root) || !strings.Contains(err.Error(), "read a.md: ") {
		t.Errorf("err = %v", err)
	}
}
