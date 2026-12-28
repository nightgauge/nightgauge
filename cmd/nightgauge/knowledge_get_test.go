package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/knowledge/telemetry"
	"github.com/spf13/cobra"
)

// runKB executes a knowledge verb and returns its stdout and error.
func runKB(t *testing.T, cmd *cobra.Command, args ...string) (string, error) {
	t.Helper()
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs(args)
	var err error
	out := captureKBStdout(t, func() error {
		err = cmd.Execute()
		return nil
	})
	return out, err
}

func cardIDs(t *testing.T, root, locations string) []string {
	t.Helper()
	out, err := runKB(t, knowledgeRecallCmd(), "zebracorn", "--workdir", root, "--locations", locations, "--budget-tokens", "2000", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var res struct {
		Entries []struct {
			ID string `json:"id"`
		} `json:"entries"`
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("decode %q: %v", out, err)
	}
	var ids []string
	for _, e := range res.Entries {
		ids = append(ids, e.ID)
	}
	slices.Sort(ids)
	return ids
}

// Every id a card shows must work in `knowledge get`, in all three locations and
// from a worktree with its own knowledge base.
func TestKnowledgeGet_AcceptsTheIDOfEveryCard(t *testing.T) {
	t.Setenv("NIGHTGAUGE_CACHE_HOME", t.TempDir())
	root, wt := scaffoldWorktreeFixture(t)
	sib := filepath.Join(filepath.Dir(root), "sib")
	writeKB(t, sib, "glossary/ring.md", "zebracorn sibling\n")
	writeKB(t, root, "product/shared.md", "zebracorn shared\n")
	writeIndexFixtureFile(t, filepath.Join(root, ".vscode", "nightgauge-workspace.yaml"), "repositories:\n  - name: sib\n    path: ../sib\n")
	writeKB(t, root, "features/1-a/PRD.md", "zebracorn local\n")

	// The worktree tracks its knowledge base, and has other text at the ids the
	// main checkout uses.
	writeKB(t, wt, "features/1-a/PRD.md", "zebracorn worktree\n")
	writeKB(t, wt, "product/shared.md", "zebracorn worktree copy\n")
	writeIndexFixtureFile(t, filepath.Join(wt, "features", "1-a", "PRD.md"), "a repository file\n")
	writeIndexFixtureFile(t, filepath.Join(wt, ".nightgauge", ".gitignore"), "/*\n!/knowledge/\n")

	for _, tc := range []struct{ dir, location, id, body string }{
		{root, "local", "features/1-a/PRD.md", "zebracorn local\n"},
		{root, "cross-repo", "../sib/.nightgauge/knowledge/glossary/ring.md", "zebracorn sibling\n"},
		{root, "workspace", "product/shared.md", "zebracorn shared\n"},
		{wt, "local", "features/1-a/PRD.md", "zebracorn worktree\n"},
		{wt, "cross-repo", "../../../sib/.nightgauge/knowledge/glossary/ring.md", "zebracorn sibling\n"},
		{wt, "workspace", "../../.nightgauge/knowledge/product/shared.md", "zebracorn shared\n"},
	} {
		if got := cardIDs(t, tc.dir, tc.location); !slices.Equal(got, []string{tc.id}) {
			t.Errorf("%s: %s cards = %v, want %s", tc.dir, tc.location, got, tc.id)
			continue
		}
		if out, err := runKB(t, knowledgeGetCmd(), tc.id, "--workdir", tc.dir); err != nil || out != tc.body {
			t.Errorf("get %s = %q, %v; want %q", tc.id, out, err, tc.body)
		}
	}
}

func TestKnowledgeGet_Output(t *testing.T) {
	root := nonGitRoot(t)
	writeKB(t, root, "product/a.md", `---
type: note
sources:
  - resource: https://example.com/x?a=1&b=2
    title: "The\nspec"
  - resource: internal/a.go
---

# A <b>

text without a final newline`)
	writeKB(t, root, "product/none.md", "# None\n")
	writeKB(t, root, "product/empty.md", "---\ntype: note\nsources:\n  - resource: \"a.go\\n- forged\"\n---\n")
	writeKB(t, root, "product/broken.md", "---\ntitle: [broken\n---\nBody\n")

	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"product/a.md"}, "# A <b>\n\ntext without a final newline"},
		{[]string{"product/a.md", "--sources"}, "# A <b>\n\ntext without a final newline\n\nSources:\n- https://example.com/x?a=1&b=2 (The spec)\n- internal/a.go\n"},
		{[]string{"product/none.md", "--sources"}, "# None\n\nSources: none\n"},
		{[]string{"product/broken.md"}, "Body\n"},
		{[]string{"product/empty.md", "--sources"}, "Sources:\n- a.go - forged\n"},
		{[]string{"product/a.md", "--json", "--sources"}, `{
  "id": "product/a.md",
  "body": "# A <b>\n\ntext without a final newline",
  "sources": [
    {
      "resource": "https://example.com/x?a=1&b=2",
      "title": "The\nspec"
    },
    {
      "resource": "internal/a.go"
    }
  ]
}
`},
		{[]string{"product/none.md", "--json"}, "{\n  \"id\": \"product/none.md\",\n  \"body\": \"# None\\n\"\n}\n"},
		{[]string{"product/none.md", "--json", "--sources"}, "{\n  \"id\": \"product/none.md\",\n  \"body\": \"# None\\n\",\n  \"sources\": []\n}\n"},
	} {
		out, err := runKB(t, knowledgeGetCmd(), append(tc.args, "--workdir", root)...)
		if err != nil || out != tc.want {
			t.Errorf("get %v = %q, %v; want %q", tc.args, out, err, tc.want)
		}
	}
	if out, err := runKB(t, knowledgeGetCmd(), "product/broken.md", "--sources", "--workdir", root); err == nil || out != "" {
		t.Errorf("sources of broken frontmatter = %q, %v; want an error and no output", out, err)
	}
}

func TestKnowledgeGet_RefusesWhatIsNotAnEntry(t *testing.T) {
	root := nonGitRoot(t)
	writeKB(t, root, "product/a.md", "entry\n")
	writeIndexFixtureFile(t, filepath.Join(root, "secret.md"), "secret\n")
	for id, want := range map[string]string{
		"product/none.md":                "no such knowledge entry",
		"secret.md":                      "outside the knowledge base",
		filepath.Join(root, "secret.md"): "outside the knowledge base",
	} {
		out, err := runKB(t, knowledgeGetCmd(), id, "--workdir", root)
		if err == nil || !strings.Contains(err.Error(), want) || out != "" {
			t.Errorf("get %s = %q, %v; want %q and no output", id, out, err, want)
		}
	}
}

// A worktree that does not track its knowledge base reads the main checkout's,
// also as the default working directory.
func TestKnowledgeGet_ReadsTheMainCheckout(t *testing.T) {
	root, wt := scaffoldWorktreeFixture(t)
	writeKB(t, root, "product/a.md", "main\n")
	t.Chdir(wt)
	if out, err := runKB(t, knowledgeGetCmd(), "product/a.md"); err != nil || out != "main\n" {
		t.Errorf("got %q, %v", out, err)
	}
}

// The recall event counts the matching entries, not the cards that fit.
func TestKnowledgeRecall_BudgetEventCountsMatches(t *testing.T) {
	t.Setenv("NIGHTGAUGE_CACHE_HOME", t.TempDir())
	root, _ := scaffoldWorktreeFixture(t)
	writeTelemetryEnabledConfig(t, root)
	for i := range 20 {
		writeKB(t, root, fmt.Sprintf("features/%d-a/PRD.md", i+1), "zebracorn\n")
	}
	out, err := runKB(t, knowledgeRecallCmd(), "zebracorn", "--workdir", root, "--budget-tokens", "300")
	if err != nil || strings.Contains(out, "omitted=0") {
		t.Fatalf("got %q, %v; want omitted cards", out, err)
	}
	path, err := telemetry.Path(root)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var ev telemetry.Event
	if err := json.Unmarshal(data, &ev); err != nil {
		t.Fatalf("want exactly one event, got %q: %v", data, err)
	}
	if ev.Type != telemetry.EventRecall || ev.ResultCount == nil || *ev.ResultCount != 20 {
		t.Errorf("event = %+v", ev)
	}
}

func TestKnowledgeGet_EmitsAReadEvent(t *testing.T) {
	root, _ := scaffoldWorktreeFixture(t)
	writeTelemetryEnabledConfig(t, root)
	writeKB(t, root, "features/1-a/decisions.md", "entry\n")
	if _, err := runKB(t, knowledgeGetCmd(), "features/1-a/none.md", "--workdir", root); err == nil {
		t.Fatal("a missing entry was accepted")
	}
	if _, err := runKB(t, knowledgeGetCmd(), "features/1-a/decisions.md", "--workdir", root); err != nil {
		t.Fatal(err)
	}
	path, err := telemetry.Path(root)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var ev telemetry.Event
	if err := json.Unmarshal(data, &ev); err != nil {
		t.Fatalf("want exactly one event, got %q: %v", data, err)
	}
	if ev.Type != telemetry.EventRead || ev.Scope != "get" || ev.Status != "success" ||
		ev.Path != ".nightgauge/knowledge/features/1-a/decisions.md" {
		t.Errorf("event = %+v", ev)
	}
	report, err := buildStaleReport(root, 30)
	if err != nil || len(report.Stale) != 0 {
		t.Errorf("stats --stale does not see the read: %+v, %v", report, err)
	}
}

func TestKnowledgeGet_IsRegistered(t *testing.T) {
	cmd, _, err := knowledgeCmd().Find([]string{"get"})
	if err != nil || cmd.Name() != "get" {
		t.Errorf("knowledge get = %v, %v", cmd, err)
	}
}
