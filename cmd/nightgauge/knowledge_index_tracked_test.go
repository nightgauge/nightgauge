package main

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

// `knowledge index --skip-if-tracked` lists entries without writing when git
// tracks the knowledge base in the starting checkout or the main one (#4401).

type indexOutput struct {
	IndexPath string           `json:"index_path"`
	CrossRepo []map[string]any `json:"cross_repo_knowledge"`
	Workspace []map[string]any `json:"workspace_kb"`
}

func writeIndexFixtureFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// indexFixture returns a main checkout and a linked worktree, with entries in
// both, one workspace-level entry and one sibling repository.
func indexFixture(t *testing.T, mainTracked, worktreeTracked bool) (string, string) {
	t.Helper()
	root, wt := scaffoldWorktreeFixture(t)
	writeIndexFixtureFile(t, filepath.Join(root, ".vscode", "nightgauge-workspace.yaml"),
		"repositories:\n  - name: sibling\n    path: ../sibling\n")
	writeIndexFixtureFile(t, filepath.Join(filepath.Dir(root), "sibling", ".nightgauge", "knowledge",
		"features", "7-x", "PRD.md"), "# PRD: sibling\n")
	for dir, tracked := range map[string]bool{root: mainTracked, wt: worktreeTracked} {
		kb := filepath.Join(dir, ".nightgauge", "knowledge")
		writeIndexFixtureFile(t, filepath.Join(kb, "features", "1-a", "PRD.md"), "# PRD: one\n")
		writeIndexFixtureFile(t, filepath.Join(kb, "product", "positioning.md"), "# Positioning\n")
		if tracked {
			writeIndexFixtureFile(t, filepath.Join(dir, ".nightgauge", ".gitignore"), "/*\n!/knowledge/\n")
		}
	}
	return root, wt
}

// snapshotKnowledge maps every path under each checkout's knowledge base to
// its content.
func snapshotKnowledge(t *testing.T, checkouts ...string) map[string]string {
	t.Helper()
	files := map[string]string{}
	for _, dir := range checkouts {
		err := filepath.WalkDir(filepath.Join(dir, ".nightgauge", "knowledge"),
			func(path string, d fs.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if d.IsDir() {
					files[path] = "<dir>"
					return nil
				}
				data, err := os.ReadFile(path)
				files[path] = string(data)
				return err
			})
		if err != nil {
			t.Fatal(err)
		}
	}
	return files
}

var generatedAt = regexp.MustCompile(`(?m)^( *at: )"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ"$`)

// maskGeneratedAt blanks the one-second build stamp, so that two runs either
// side of a second boundary compare equal. Everything else still has to match.
func maskGeneratedAt(files map[string]string) map[string]string {
	masked := make(map[string]string, len(files))
	for path, body := range files {
		masked[path] = generatedAt.ReplaceAllString(body, `$1"<at>"`)
	}
	return masked
}

func runIndexText(t *testing.T, from string, args ...string) (stdout, stderr string) {
	t.Helper()
	var errOut strings.Builder
	cmd := knowledgeIndexCmd()
	cmd.SetErr(&errOut)
	cmd.SetArgs(append([]string{"--cross-repo", "--workspace", "--workdir", from}, args...))
	stdout = captureKBStdout(t, cmd.Execute)
	return stdout, errOut.String()
}

func runIndexJSON(t *testing.T, from string, args ...string) (indexOutput, string) {
	t.Helper()
	stdout, stderr := runIndexText(t, from, append([]string{"--json"}, args...)...)
	var out indexOutput
	if err := json.Unmarshal([]byte(stdout), &out); err != nil {
		t.Fatalf("decode %q: %v", stdout, err)
	}
	if len(out.CrossRepo) == 0 || len(out.Workspace) == 0 {
		t.Fatalf("fixture lists no entries, so comparing them proves nothing: %s", stdout)
	}
	return out, stderr
}

func TestKnowledgeIndex_SkipIfTrackedWritesNothing(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		mainTracked, worktreeTracked bool
		fromWorktree                 bool
	}{
		{"both opted in, from main", true, true, false},
		{"both opted in, from worktree", true, true, true},
		{"only main opted in, from worktree", true, false, true},
		{"only worktree opted in, from worktree", false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, wt := indexFixture(t, tc.mainTracked, tc.worktreeTracked)
			from := root
			if tc.fromWorktree {
				from = wt
			}
			before := snapshotKnowledge(t, root, wt)

			got, stderr := runIndexJSON(t, from, "--skip-if-tracked")
			text, _ := runIndexText(t, from, "--skip-if-tracked")

			if after := snapshotKnowledge(t, root, wt); !reflect.DeepEqual(before, after) {
				t.Errorf("knowledge files changed:\nbefore %v\nafter  %v", before, after)
			}
			if got.IndexPath != "" {
				t.Errorf("index_path = %q, want empty: nothing was written", got.IndexPath)
			}
			if !strings.Contains(stderr, "Index not written") {
				t.Errorf("stderr does not say why: %q", stderr)
			}
			if strings.Contains(text, "Index written") {
				t.Errorf("text output claims a write:\n%s", text)
			}

			// Without the flag an opted-in repository is still indexed: in the
			// worktree when that is opted in, else in the main checkout.
			plain, _ := runIndexJSON(t, from)
			indexed, untouched := root, wt
			if tc.fromWorktree && tc.worktreeTracked {
				indexed, untouched = wt, root
			}
			if _, err := os.Stat(filepath.Join(indexed, ".nightgauge", "knowledge", "index.md")); err != nil {
				t.Errorf("index without the flag: %v", err)
			}
			if _, err := os.Stat(filepath.Join(untouched, ".nightgauge", "knowledge", "index.md")); err == nil {
				t.Errorf("index.md also written in %s", untouched)
			}
			if !reflect.DeepEqual(got.CrossRepo, plain.CrossRepo) || !reflect.DeepEqual(got.Workspace, plain.Workspace) {
				t.Errorf("entries differ:\nwith flag %+v\nwithout   %+v", got, plain)
			}
		})
	}
}

func TestKnowledgeIndex_SkipIfTrackedChangesNothingByDefault(t *testing.T) {
	for _, fromWorktree := range []bool{false, true} {
		root, wt := indexFixture(t, false, false)
		from := root
		if fromWorktree {
			from = wt
		}
		empty := snapshotKnowledge(t, root, wt)
		plain, _ := runIndexJSON(t, from)
		want := maskGeneratedAt(snapshotKnowledge(t, root, wt))

		// Back to the starting state, so the flagged run has to write it all.
		for path := range want {
			if _, existed := empty[path]; !existed {
				if err := os.RemoveAll(path); err != nil {
					t.Fatal(err)
				}
			}
		}
		flagged, stderr := runIndexJSON(t, from, "--skip-if-tracked")
		if got := maskGeneratedAt(snapshotKnowledge(t, root, wt)); !reflect.DeepEqual(got, want) || len(got) == len(empty) {
			t.Errorf("fromWorktree=%v: files with the flag = %v, want %v", fromWorktree, got, want)
		}
		if !reflect.DeepEqual(flagged, plain) || flagged.IndexPath == "" {
			t.Errorf("fromWorktree=%v: output with the flag = %+v, want %+v", fromWorktree, flagged, plain)
		}
		if text, _ := runIndexText(t, from, "--skip-if-tracked"); !strings.Contains(text, "Index written: ") {
			t.Errorf("fromWorktree=%v: text output does not report the write:\n%s", fromWorktree, text)
		}
		if stderr != "" {
			t.Errorf("fromWorktree=%v: unexpected stderr %q", fromWorktree, stderr)
		}
	}
}

// Siblings and the workspace root are the primary checkout's from everywhere
// (#4276). The manifest and one workspace entry exist only there.
func TestKnowledgeIndex_SameSharedEntriesFromBothCheckouts(t *testing.T) {
	for _, tracked := range []bool{true, false} {
		root, wt := indexFixture(t, tracked, tracked)
		writeIndexFixtureFile(t, filepath.Join(root, ".nightgauge", "knowledge", "architecture", "only-primary.md"), "# Only here\n")
		writeIndexFixtureFile(t, filepath.Join(wt, ".nightgauge", "knowledge", "architecture", "only-worktree.md"), "# Only there\n")
		main, _ := runIndexJSON(t, root)
		linked, _ := runIndexJSON(t, wt)
		if !reflect.DeepEqual(main.CrossRepo, linked.CrossRepo) || !reflect.DeepEqual(main.Workspace, linked.Workspace) {
			t.Errorf("tracked=%v: entries differ:\nprimary  %+v\nworktree %+v", tracked, main, linked)
		}
		listed, _ := json.Marshal(linked.Workspace)
		if !strings.Contains(string(listed), "only-primary.md") || strings.Contains(string(listed), "only-worktree.md") {
			t.Errorf("tracked=%v: workspace entries are not the primary checkout's: %s", tracked, listed)
		}
	}
}

// A metadata index built in an opted-in worktree can be committed, so sibling
// paths and the backlinks naming them must not depend on where the worktree is.
func TestKnowledgeReindex_SiblingPathsDoNotNameTheWorktree(t *testing.T) {
	root, wt := indexFixture(t, true, true)
	sibling := filepath.Join(filepath.Dir(root), "sibling", ".nightgauge", "knowledge", "features", "7-x")
	writeIndexFixtureFile(t, filepath.Join(sibling, "PRD.md"), "# PRD: sibling\n\nSee [[#1]].\n")

	entries := func(from string) (paths, linkedBy []string) {
		cmd := knowledgeReindexCmd()
		cmd.SetArgs([]string{"--workdir", from, "--json"})
		captureKBStdout(t, cmd.Execute)
		data, err := os.ReadFile(filepath.Join(from, ".nightgauge", "knowledge", ".index.json"))
		if err != nil {
			t.Fatal(err)
		}
		var idx struct {
			Entries []struct {
				Path      string   `json:"path"`
				Kind      string   `json:"kind"`
				Backlinks []string `json:"backlinks"`
			} `json:"entries"`
		}
		if err := json.Unmarshal(data, &idx); err != nil {
			t.Fatal(err)
		}
		for _, e := range idx.Entries {
			if e.Kind == "repo-topic" {
				paths = append(paths, e.Path)
			}
			linkedBy = append(linkedBy, e.Backlinks...)
		}
		return paths, linkedBy
	}

	want := []string{"../sibling/.nightgauge/knowledge/features/7-x/PRD.md"}
	for name, from := range map[string]string{"primary": root, "worktree": wt} {
		paths, backlinks := entries(from)
		if !reflect.DeepEqual(paths, want) || !reflect.DeepEqual(backlinks, want) {
			t.Errorf("%s: sibling paths = %v, backlinks = %v, want %v for both", name, paths, backlinks, want)
		}
	}
}
