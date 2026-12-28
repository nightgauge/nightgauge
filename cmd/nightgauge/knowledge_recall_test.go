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
