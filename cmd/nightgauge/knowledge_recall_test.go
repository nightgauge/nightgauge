package main

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestKnowledgeRecall_LocationsDefault(t *testing.T) {
	flag := knowledgeRecallCmd().Flags().Lookup("locations")
	if flag == nil {
		t.Fatal("knowledge recall has no --locations flag")
	}
	if want := "local,cross-repo,workspace"; flag.DefValue != want {
		t.Errorf("--locations default = %q, want %q", flag.DefValue, want)
	}
}

// --scopes was renamed to --locations with no alias (#4505).
func TestKnowledgeRecall_ScopesFlagIsUnknown(t *testing.T) {
	cmd := knowledgeRecallCmd()
	cmd.SetArgs([]string{"query", "--workdir", t.TempDir(), "--scopes", "local"})
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "unknown flag: --scopes") {
		t.Fatalf("err = %v, want unknown flag: --scopes", err)
	}
}

func TestKnowledgeRecall_LocationsSelectsKinds(t *testing.T) {
	t.Setenv("NIGHTGAUGE_CACHE_HOME", t.TempDir())
	root := t.TempDir()
	kb := filepath.Join(root, ".nightgauge", "knowledge")
	for _, rel := range []string{"features/7-x/PRD.md", "product/positioning.md"} {
		path := filepath.Join(kb, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("# Zebracorn\n\nzebracorn notes\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	for _, tc := range []struct {
		locations string
		want      []string
	}{
		{"local", []string{"issue"}},
		{"workspace", []string{"workspace"}},
		{"local, ,workspace", []string{"issue", "workspace"}},
	} {
		cmd := knowledgeRecallCmd()
		cmd.SetArgs([]string{"zebracorn", "--workdir", root, "--locations", tc.locations, "--json"})
		out := captureKBStdout(t, cmd.Execute)
		var res struct {
			Hits []struct {
				Kind string `json:"kind"`
			} `json:"hits"`
		}
		if err := json.Unmarshal([]byte(out), &res); err != nil {
			t.Fatalf("decode %q: %v", out, err)
		}
		var got []string
		for _, h := range res.Hits {
			got = append(got, h.Kind)
		}
		slices.Sort(got)
		if !slices.Equal(got, tc.want) {
			t.Errorf("--locations %q: kinds = %v, want %v", tc.locations, got, tc.want)
		}
	}
}

// A typo used to match nothing, print "No results" and exit 0 (#4503).
func TestKnowledgeRecall_UnknownLocationFails(t *testing.T) {
	cache := t.TempDir()
	t.Setenv("NIGHTGAUGE_CACHE_HOME", cache)
	cmd := knowledgeRecallCmd()
	cmd.SetArgs([]string{"query", "--workdir", t.TempDir(), "--locations", "local,worksapce"})
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	err := cmd.Execute()
	if err == nil {
		t.Fatal("an unknown location was accepted")
	}
	for _, want := range []string{`"worksapce"`, "local, cross-repo, workspace"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want it to contain %s", err, want)
		}
	}
	if left, _ := os.ReadDir(cache); len(left) != 0 {
		t.Errorf("the index was built before the check: %v", left)
	}
}

func TestParseLocationList(t *testing.T) {
	got, err := parseLocationList(" Local, ,CROSS-REPO,workspace,")
	if want := []string{"local", "cross-repo", "workspace"}; err != nil || !slices.Equal(got, want) {
		t.Errorf("got %v, %v, want %v", got, err, want)
	}
}

func TestKnowledgeRecall_BudgetBelowTheMinimumFails(t *testing.T) {
	cache := t.TempDir()
	t.Setenv("NIGHTGAUGE_CACHE_HOME", cache)
	for _, n := range []string{"299", "0", "-1"} {
		out, err := runKB(t, knowledgeRecallCmd(), "q", "--workdir", t.TempDir(), "--budget-tokens="+n)
		if err == nil || !strings.Contains(err.Error(), "at least 300") || out != "" {
			t.Errorf("--budget-tokens=%s: %q, %v; want an error that names 300", n, out, err)
		}
	}
	if left, _ := os.ReadDir(cache); len(left) != 0 {
		t.Errorf("the index was built before the check: %v", left)
	}
	if _, err := runKB(t, knowledgeRecallCmd(), "q", "--workdir", t.TempDir(), "--budget-tokens=300", "--limit=5"); err == nil {
		t.Error("--limit was accepted with --budget-tokens")
	}
}

func TestKnowledgeRecall_BudgetWarnsAboutABrokenConfig(t *testing.T) {
	t.Setenv("NIGHTGAUGE_CACHE_HOME", t.TempDir())
	root := nonGitRoot(t)
	writeKB(t, root, "features/7-x/PRD.md", "zebracorn\n")
	writeIndexFixtureFile(t, filepath.Join(root, ".nightgauge", "config.yaml"), "knowledge: [\n")
	out, err := runKB(t, knowledgeRecallCmd(), "zebracorn", "--workdir", root, "--budget-tokens", "300")
	if err != nil || !strings.Contains(out, "warning: the config could not be loaded") || !strings.Contains(out, "\nfeatures/7-x/PRD.md\n") {
		t.Errorf("got %q, %v", out, err)
	}
}

// The cards are an additional output: without the flag nothing changes (#4506).
func TestKnowledgeRecall_WithoutABudgetIsUnchanged(t *testing.T) {
	t.Setenv("NIGHTGAUGE_CACHE_HOME", t.TempDir())
	root := nonGitRoot(t)
	writeKB(t, root, "features/7-x/PRD.md", "---\ntype: prd\ntitle: Hidden title\n---\n\n# Zebracorn\n\nnotes\n")

	out, err := runKB(t, knowledgeRecallCmd(), "zebracorn", "--workdir", root)
	want := "Recall results for \"zebracorn\" (1 total hits, showing top 1)\n\n" +
		"RANK SCORE    PATH                                                         SNIPPET\n" +
		strings.Repeat("-", 100) + "\n" +
		"1    0.245    .nightgauge/knowledge/features/7-x/PRD.md                    # Zebracorn\n"
	if err != nil || out != want {
		t.Errorf("text = %q, %v\nwant %q", out, err, want)
	}

	out, err = runKB(t, knowledgeRecallCmd(), "zebracorn", "--workdir", root, "--json")
	var res map[string]any
	if err != nil || json.Unmarshal([]byte(out), &res) != nil {
		t.Fatalf("json = %q, %v", out, err)
	}
	id, _ := res["query_id"].(string)
	wantJSON := `{
  "query_id": "<id>",
  "query": "zebracorn",
  "hits": [
    {
      "rank": 1,
      "score": 0.245,
      "path": ".nightgauge/knowledge/features/7-x/PRD.md",
      "kind": "issue",
      "issue_number": 7,
      "snippet": "# Zebracorn",
      "trust_tier": "unverified",
      "status": "stable",
      "stale": false,
      "lifecycle_multiplier": 0.85
    }
  ],
  "total_hits": 1
}
`
	if got := strings.Replace(out, id, "<id>", 1); id == "" || got != wantJSON {
		t.Errorf("json = %s\nwant %s", got, wantJSON)
	}
}

func TestKnowledgeRecall_InvalidFilterFails(t *testing.T) {
	cache := t.TempDir()
	t.Setenv("NIGHTGAUGE_CACHE_HOME", cache)
	for flag, values := range map[string][]string{
		"--as-of":              {"", "yesterday", "2026-06-01", "2026-06-01T00:00:00"},
		"--namespace":          {"", "/a", "a/", "a//b", "../a"},
		"--classification-max": {"", "secret", "Public"},
	} {
		for _, value := range values {
			out, err := runKB(t, knowledgeRecallCmd(), "q", "--workdir", t.TempDir(), flag+"="+value)
			if err == nil || !strings.Contains(err.Error(), flag+": ") || out != "" {
				t.Errorf("%s=%q: %q, %v; want an error that names the flag", flag, value, out, err)
			}
		}
	}
	if left, _ := os.ReadDir(cache); len(left) != 0 {
		t.Errorf("the index was built before the check: %v", left)
	}
}

func TestKnowledgeRecall_FiltersWithAndWithoutABudget(t *testing.T) {
	t.Setenv("NIGHTGAUGE_CACHE_HOME", t.TempDir())
	root := nonGitRoot(t)
	entry := func(name, frontmatter string) {
		writeKB(t, root, "features/"+name+"/PRD.md", "---\ntype: prd\n"+frontmatter+"---\n\nzebracorn\n")
	}
	entry("1-old", "generated:\n  by: human:t\n  at: \"2026-01-01T00:00:00Z\"\nng:\n  scope: a/b\n")
	entry("2-new", "generated:\n  by: human:t\n  at: \"2026-03-01T00:00:00Z\"\nng:\n  scope: a/bc\n  supersedes: [features/1-old/PRD.md]\n")
	entry("3-secret", "generated:\n  by: human:t\n  at: \"2026-03-01T00:00:00Z\"\nng:\n  classification: restricted\n")

	for _, tc := range []struct {
		args []string
		want []string
	}{
		{nil, []string{"2-new"}},
		{[]string{"--as-of", "2026-02-01T00:00:00Z"}, []string{"1-old"}},
		{[]string{"--namespace", "a/b"}, nil},
		{[]string{"--namespace", "a/b", "--as-of", "2026-02-01T00:00:00Z"}, []string{"1-old"}},
		{[]string{"--classification-max", "restricted"}, []string{"2-new", "3-secret"}},
	} {
		for _, budget := range [][]string{nil, {"--budget-tokens", "1000"}} {
			args := slices.Concat([]string{"zebracorn", "--workdir", root, "--json"}, tc.args, budget)
			out, err := runKB(t, knowledgeRecallCmd(), args...)
			if err != nil {
				t.Fatalf("%v: %v", args, err)
			}
			var got []string
			for _, name := range []string{"1-old", "2-new", "3-secret"} {
				if strings.Contains(out, "features/"+name+"/PRD.md") {
					got = append(got, name)
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("%v %v: entries = %q, want %q", tc.args, budget, got, tc.want)
			}
		}
	}
}
