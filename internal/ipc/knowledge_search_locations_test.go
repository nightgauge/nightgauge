package ipc

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/nightgauge/nightgauge/internal/layout/layouttest"
)

func TestKnowledgeSearch_Locations(t *testing.T) {
	root := layouttest.Repo(t)
	for rel, content := range map[string]string{
		".nightgauge/knowledge/features/7-cache/decisions.md": "---\ntype: decisions\n---\n\n# Watermark cache\n",
		".nightgauge/knowledge/architecture/buffers.md":       "---\ntype: architecture\n---\n\n# Watermark buffers\n",
		"sibling/.nightgauge/knowledge/glossary/ring.md":      "---\ntype: glossary\n---\n\n# Watermark ring\n",
		".vscode/nightgauge-workspace.yaml":                   "repositories:\n  - name: sibling\n    path: sibling\n",
	} {
		path := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	all := []string{"buffers.md", "decisions.md", "ring.md"}
	s := NewServer(nil, WithWorkspaceRoot(root))

	for _, tc := range []struct {
		name, params string
		want         []string
	}{
		{"all by default", `{"query":"watermark"}`, all},
		{"the old name is ignored", `{"query":"watermark","scope":["local"]}`, all},
		{"local", `{"query":"watermark","locations":["local"]}`, []string{"decisions.md"}},
		{"workspace", `{"query":"watermark","locations":["workspace"]}`, []string{"buffers.md"}},
		{"cross-repo", `{"query":"watermark","locations":["cross-repo"]}`, []string{"ring.md"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := s.methods["knowledge.search"](context.Background(), json.RawMessage(tc.params))
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, h := range res.(KnowledgeSearchResult).Hits {
				got = append(got, filepath.Base(h.Path))
			}
			slices.Sort(got)
			if !slices.Equal(got, tc.want) {
				t.Errorf("hits = %v, want %v", got, tc.want)
			}
		})
	}
}
