package main

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/gittest"
	"github.com/nightgauge/nightgauge/internal/knowledge"
	"github.com/nightgauge/nightgauge/internal/knowledge/okf"
	"github.com/nightgauge/nightgauge/internal/knowledge/telemetry"
	"github.com/spf13/pflag"
)

// setObserveEnv sets the actor's inputs. Every observe test calls it, because the
// suite itself can run inside a pipeline stage.
func setObserveEnv(t *testing.T, stage, model string) {
	t.Helper()
	t.Setenv(stageEnvVar, stage)
	t.Setenv(dispatchModelEnvVar, model)
}

func pinKnowledgeClock(t *testing.T) {
	t.Helper()
	orig := okf.Now
	okf.Now = func() time.Time { return time.Date(2026, 3, 5, 4, 30, 0, 0, time.UTC) }
	t.Cleanup(func() { okf.Now = orig })
}

// nonGitRoot is a workspace that is not inside any repository.
func nonGitRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(root))
	return root
}

// runObserve returns the command's stdout and error.
func runObserve(t *testing.T, body string, args ...string) (string, error) {
	t.Helper()
	cmd := knowledgeObserveCmd()
	cmd.SetIn(strings.NewReader(body))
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

type observeOutput struct {
	ID    string `json:"id"`
	Path  string `json:"path"`
	Actor string `json:"actor"`
}

func decodeObserve(t *testing.T, out string) observeOutput {
	t.Helper()
	var res observeOutput
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("decode %q: %v", out, err)
	}
	return res
}

// A flag for an actor, trust, verified or classification would let the caller
// choose its own provenance. Adding any flag must be a decision made here.
func TestKnowledgeObserve_FlagsAreExactly(t *testing.T) {
	var got []string
	knowledgeObserveCmd().Flags().VisitAll(func(f *pflag.Flag) { got = append(got, f.Name) })
	slices.Sort(got)
	if want := []string{"issue", "json", "source", "title", "workdir"}; !slices.Equal(got, want) {
		t.Errorf("flags = %v, want %v", got, want)
	}
}

func TestKnowledgeObserve_IsRegistered(t *testing.T) {
	cmd, _, err := knowledgeCmd().Find([]string{"observe"})
	if err != nil || cmd.Name() != "observe" {
		t.Errorf("knowledge observe = %v, %v", cmd, err)
	}
}

func TestKnowledgeObserve_JSONGolden(t *testing.T) {
	setObserveEnv(t, "", "")
	pinKnowledgeClock(t)
	root := nonGitRoot(t)
	out, err := runObserve(t, "Seen twice.\n", "--title", "Tests need Docker", "--issue", "42", "--workdir", root, "--json")
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(filepath.Join("testdata", "knowledge-observe.golden.json"))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.ReplaceAll(out, root, "<root>"); got != string(want) {
		t.Errorf("--json = %s\nwant %s", got, want)
	}
}

func TestKnowledgeObserve_ActorIsBuiltByTheBinary(t *testing.T) {
	for _, tc := range []struct{ name, stage, model, want string }{
		{"in a stage", "feature-dev", "claude-test-1", "feature-dev/claude-test-1"},
		{"outside a stage", "", "", "process:knowledge-observe"},
		{"a model without a stage", "", "claude-test-1", "process:knowledge-observe"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setObserveEnv(t, tc.stage, tc.model)
			out, err := runObserve(t, "b", "--title", "t", "--workdir", nonGitRoot(t), "--json")
			if err != nil {
				t.Fatal(err)
			}
			res := decodeObserve(t, out)
			block, err := okf.ParseFrontmatterFile(res.Path)
			if err != nil {
				t.Fatal(err)
			}
			if res.Actor != tc.want || block.Generated == nil || block.Generated.By != tc.want {
				t.Errorf("reported %q, stored %+v, want %q", res.Actor, block.Generated, tc.want)
			}
		})
	}
}

func TestKnowledgeObserve_FailuresWriteNothing(t *testing.T) {
	for _, tc := range []struct {
		name, stage, body string
		args              []string
		want              string
	}{
		{"stage without a model", "feature-dev", "b", []string{"--title", "t"}, dispatchModelEnvVar},
		{"no title", "", "b", nil, `"title" not set`},
		{"empty title", "", "b", []string{"--title", ""}, "empty title"},
		{"empty body", "", "", []string{"--title", "t"}, "empty body"},
		{"body too large", "", strings.Repeat("a", knowledge.MaxObservationBytes+1), []string{"--title", "t"}, "larger than"},
		{"body too large, cut inside a character", "", strings.Repeat("é", knowledge.MaxObservationBytes), []string{"--title", "t"}, "larger than"},
		{"zero issue", "", "b", []string{"--title", "t", "--issue", "0"}, "--issue"},
		{"invalid source", "", "b", []string{"--title", "t", "--source", "http://example.com"}, "https://"},
		{"positional argument", "", "b", []string{"--title", "t", "text"}, "unknown command"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setObserveEnv(t, tc.stage, "")
			root := nonGitRoot(t)
			_, err := runObserve(t, tc.body, append(tc.args, "--workdir", root)...)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want one containing %q", err, tc.want)
			}
			if err != nil && strings.Contains(err.Error(), "--generated-by") {
				t.Errorf("err = %v suggests a flag observe does not have", err)
			}
			if left, _ := os.ReadDir(root); len(left) != 0 {
				t.Errorf("left %v behind", left)
			}
		})
	}
}

func TestKnowledgeObserve_SurvivesRemovalOfTheWorktree(t *testing.T) {
	setObserveEnv(t, "", "")
	root, wt := scaffoldWorktreeFixture(t)
	out, err := runObserve(t, "b", "--title", "t", "--workdir", wt, "--json")
	if err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "worktree", "remove", "--force", wt)

	res := decodeObserve(t, out)
	if want := filepath.Join(root, ".nightgauge", "knowledge", filepath.FromSlash(res.ID)); res.Path != want {
		t.Errorf("path = %s, want %s", res.Path, want)
	}
	if _, err := os.Stat(res.Path); err != nil {
		t.Errorf("the entry went with the worktree: %v", err)
	}
}

func TestKnowledgeObserve_RecallFindsIt(t *testing.T) {
	setObserveEnv(t, "", "")
	t.Setenv("NIGHTGAUGE_CACHE_HOME", t.TempDir())
	root := nonGitRoot(t)

	recallHits := func(locations string) []string {
		cmd := knowledgeRecallCmd()
		cmd.SetArgs([]string{"zebracorn", "--workdir", root, "--locations", locations, "--json"})
		var res struct {
			Hits []struct {
				Path string `json:"path"`
				Kind string `json:"kind"`
			} `json:"hits"`
		}
		out := captureKBStdout(t, cmd.Execute)
		if err := json.Unmarshal([]byte(out), &res); err != nil {
			t.Fatalf("decode %q: %v", out, err)
		}
		var hits []string
		for _, h := range res.Hits {
			hits = append(hits, h.Kind+" "+filepath.Base(h.Path))
		}
		slices.Sort(hits)
		return hits
	}

	var want []string
	// The second round reads a warm cache that does not have the new entry yet.
	for _, title := range []string{"First", "Second"} {
		out, err := runObserve(t, "a zebracorn appeared", "--title", title, "--workdir", root, "--json")
		if err != nil {
			t.Fatal(err)
		}
		want = append(want, "observation "+filepath.Base(decodeObserve(t, out).Path))
		if got := recallHits("local"); !slices.Equal(got, want) {
			t.Errorf("local hits = %v, want %v", got, want)
		}
	}
	if got := recallHits("workspace"); len(got) != 0 {
		t.Errorf("workspace hits = %v, want none", got)
	}
}

func TestKnowledgeObserve_DefaultsToTheWorkingDirectory(t *testing.T) {
	setObserveEnv(t, "", "")
	pinKnowledgeClock(t)
	root := nonGitRoot(t)
	t.Chdir(root)
	out, err := runObserve(t, "b", "--title", "t")
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(root, ".nightgauge", "knowledge", "observations", "2026-03-05-t.md")
	if out != "Observed: "+want+"\n" {
		t.Errorf("output = %q, want the absolute path %s", out, want)
	}
	if _, err := os.Stat(want); err != nil {
		t.Error(err)
	}
}

func TestKnowledgeObserve_EmitsAWriteEvent(t *testing.T) {
	setObserveEnv(t, "", "")
	pinKnowledgeClock(t)
	root, _ := scaffoldWorktreeFixture(t)
	writeTelemetryEnabledConfig(t, root)
	if _, err := runObserve(t, "b", "--title", "t", "--issue", "42", "--workdir", root); err != nil {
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
	if ev.Type != telemetry.EventWrite || ev.Scope != "observe" || ev.IssueNumber != 42 ||
		ev.Path != ".nightgauge/knowledge/observations/2026-03-05-42-t.md" {
		t.Errorf("event = %+v", ev)
	}
}

// Only regular entries are recalled: navigation files are not knowledge, and a
// symlink could quote a file from outside the knowledge base.
func TestKnowledgeRecall_SkipsWhatIsNotAnObservation(t *testing.T) {
	t.Setenv("NIGHTGAUGE_CACHE_HOME", t.TempDir())
	root := nonGitRoot(t)
	const text = "# X\n\nzebracorn\n"
	writeKB(t, root, "observations/2026-03-05-real.md", text)
	writeKB(t, root, "observations/index.md", text)
	writeKB(t, root, "observations/notes.txt", text)
	outside := filepath.Join(t.TempDir(), "secret.md")
	writeIndexFixtureFile(t, outside, text)
	if err := os.Symlink(outside, filepath.Join(root, ".nightgauge", "knowledge", "observations", "link.md")); err != nil {
		t.Logf("symlinks unavailable: %v", err)
	}

	cmd := knowledgeRecallCmd()
	cmd.SetArgs([]string{"zebracorn", "--workdir", root, "--json"})
	var res struct {
		Hits []struct {
			Path string `json:"path"`
		} `json:"hits"`
	}
	out := captureKBStdout(t, cmd.Execute)
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("decode %q: %v", out, err)
	}
	if len(res.Hits) != 1 || filepath.Base(res.Hits[0].Path) != "2026-03-05-real.md" {
		t.Errorf("hits = %+v, want only the real entry", res.Hits)
	}
}

func TestKnowledgeRecall_SkipsASymlinkedObservationsDirectory(t *testing.T) {
	t.Setenv("NIGHTGAUGE_CACHE_HOME", t.TempDir())
	root, outside := nonGitRoot(t), t.TempDir()
	writeIndexFixtureFile(t, filepath.Join(outside, "secret.md"), "# X\n\nzebracorn\n")
	kb := filepath.Join(root, ".nightgauge", "knowledge")
	if err := os.MkdirAll(kb, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(kb, okf.ObservationsDir)); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	cmd := knowledgeRecallCmd()
	cmd.SetArgs([]string{"zebracorn", "--workdir", root, "--json"})
	if out := captureKBStdout(t, cmd.Execute); strings.Contains(out, "secret.md") {
		t.Errorf("recall followed a symlink out of the knowledge base: %s", out)
	}
}
