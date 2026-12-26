package skillrender

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/gittest"
)

// postMergeKnowledgeBlock returns the shell of Steps 7.2.5 and 7.2.6 with the
// tracked check they share.
func postMergeKnowledgeBlock(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", filepath.FromSlash(prMergePostMergeRel)))
	if err != nil {
		t.Fatal(err)
	}
	block := nthFencedBashAfter(t, string(data), "#### Step 7.1–7.2: Post-Merge Label, Board, and Closure", 1)
	start := strings.Index(block, "# Steps 7.2.5 and 7.2.6 are skipped")
	end := strings.Index(block, "# Write issue_closed")
	if start < 0 || end < start {
		t.Fatalf("knowledge steps not found in %s", prMergePostMergeRel)
	}
	return block[start:end]
}

// pr-merge's Steps 7.2.5 and 7.2.6 write to the knowledge base, so they are
// skipped where git tracks it, as `nightgauge knowledge tracked` answers for
// the run's checkout or the main one (#4401).
func TestPostMergeKnowledge_SkippedWhenTracked(t *testing.T) {
	block := postMergeKnowledgeBlock(t)

	for _, tc := range []struct {
		name     string
		tracked  string // "main", "worktree" or "" for neither
		fail     bool   // `knowledge tracked` exits 1
		wantSkip bool
	}{
		{name: "worktree opted in", tracked: "worktree", wantSkip: true},
		{name: "only main checkout opted in", tracked: "main", wantSkip: true},
		{name: "default repository"},
		{name: "check fails", tracked: "worktree", fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			root, wt := filepath.Join(base, "repo"), filepath.Join(base, "wt")
			if err := os.MkdirAll(root, 0o755); err != nil {
				t.Fatal(err)
			}
			gittest.Run(t, root, "init", "-q", "-b", "main")
			gittest.SetConfig(t, root, "user.email", "test@test", "user.name", "test")
			gittest.Run(t, root, "commit", "-q", "--allow-empty", "-m", "initial")
			prd := filepath.Join(root, ".nightgauge", "knowledge", "features", "42-x", "PRD.md")
			if err := os.MkdirAll(filepath.Dir(prd), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(prd, []byte("# PRD\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			gittest.Run(t, root, "add", "-f", ".nightgauge/knowledge")
			gittest.Run(t, root, "commit", "-q", "-m", "knowledge")
			gittest.Run(t, root, "worktree", "add", "-q", wt, "-b", "feat/42-x")

			trackedDir := map[string]string{"main": root, "worktree": wt}[tc.tracked]
			failFlag := ""
			if tc.fail {
				failFlag = "1"
			}
			calls := filepath.Join(base, "calls.log")
			stub := filepath.Join(base, "nightgauge")
			script := `#!/bin/sh
echo "$*" >> "$CALLS"
case "$1 $2" in
  'knowledge tracked')
    [ -z "$FAIL" ] || exit 1
    if [ "$4" = "$TRACKED_DIR" ]; then echo '{"tracked":true}'; else echo '{"tracked":false}'; fi ;;
  'knowledge prune-empty') echo '{"pruned":[]}' ;;
  'knowledge index') echo '{"index_path":".nightgauge/knowledge/index.md"}' ;;
esac
`
			if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}

			cmd := exec.Command("bash", "-c", block)
			cmd.Dir = wt
			cmd.Env = []string{
				"PATH=" + sandboxPath(t),
				"HOME=" + t.TempDir(),
				"BINARY=" + stub,
				"ISSUE_NUMBER=42",
				"ISSUE_CLOSED=true",
				"CALLS=" + calls,
				"TRACKED_DIR=" + trackedDir,
				"FAIL=" + failFlag,
			}
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("block failed: %v\n%s", err, out)
			}
			if warned := strings.Contains(string(out), "WARNING: could not tell"); warned != tc.fail {
				t.Errorf("warned = %v, want %v\n%s", warned, tc.fail, out)
			}
			log, _ := os.ReadFile(calls)
			for verb, reason := range map[string]string{
				"knowledge prune-empty": "Skipping knowledge prune: git tracks",
				"knowledge index":       "Skipping knowledge index: git tracks",
			} {
				if called := strings.Contains(string(log), verb); called == tc.wantSkip {
					t.Errorf("%s called = %v, want %v\ncalls:\n%s", verb, called, !tc.wantSkip, log)
				}
				if said := strings.Contains(string(out), reason); said != tc.wantSkip {
					t.Errorf("printed %q = %v, want %v\n%s", reason, said, tc.wantSkip, out)
				}
			}
		})
	}
}

// The step refreshes the primary checkout's index from a linked worktree and
// never commits. It runs the real binary: a stub accepted a verb that does not
// exist, so the step never worked (#4396).
func TestPostMergeKnowledgeIndex_RealBinary(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the full CLI")
	}
	block := postMergeKnowledgeBlock(t)
	_, step, found := strings.Cut(block, "# Step 7.2.6")
	if !found {
		t.Fatalf("Step 7.2.6 not found in %s", prMergePostMergeRel)
	}
	for _, banned := range []string{"git add", "git commit"} {
		if strings.Contains(step, banned) {
			t.Errorf("Step 7.2.6 contains %q", banned)
		}
	}

	path := sandboxPath(t)
	yq, err := exec.LookPath("yq")
	if err != nil {
		t.Skip("yq is not on PATH; the skill's shell needs it")
	}
	if err := os.Symlink(yq, filepath.Join(path, "yq")); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(t.TempDir(), "nightgauge")
	build := exec.Command("go", "build", "-o", binary, "./cmd/nightgauge")
	build.Dir = filepath.Join("..", "..")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("building the CLI: %v\n%s", err, out)
	}
	failing := filepath.Join(t.TempDir(), "nightgauge")
	if err := os.WriteFile(failing, []byte(`#!/bin/sh
case "$1 $2" in
  'knowledge tracked') echo '{"tracked":false}' ;;
  'knowledge index') echo 'disk is full' >&2; exit 1 ;;
esac
`), 0o755); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name        string
		config      string
		uncommitted bool   // the config exists only in the primary checkout
		mainConfig  string // replaces the primary checkout's config once the worktree exists
		fromMain    bool   // run in the primary checkout, not the worktree
		noKnowledge bool
		binary      string
		wantIndex   bool
		wantOut     string // "" means the step prints nothing
	}{
		{name: "true", config: "knowledge:\n  auto_index: true\n", binary: binary, wantIndex: true, wantOut: "Knowledge index refreshed"},
		{name: "absent", config: "knowledge: {}\n", binary: binary, wantIndex: true, wantOut: "Knowledge index refreshed"},
		{name: "false", config: "knowledge:\n  auto_index: false\n", binary: binary},
		{name: "false only in the primary checkout", config: "knowledge:\n  auto_index: false\n", uncommitted: true, binary: binary},
		{name: "knowledge disabled", config: "knowledge:\n  enabled: false\n", binary: binary},
		{name: "worktree config wins", config: "knowledge:\n  auto_index: false\n", mainConfig: "knowledge:\n  auto_index: true\n", binary: binary},
		{name: "run from the primary checkout", config: "knowledge: {}\n", fromMain: true, binary: binary, wantIndex: true, wantOut: "Knowledge index refreshed"},
		{name: "no binary", config: "knowledge: {}\n", wantOut: "WARNING: nightgauge binary not found"},
		{name: "no knowledge directory", config: "knowledge: {}\n", noKnowledge: true, binary: binary},
		{name: "command fails", config: "knowledge: {}\n", binary: failing, wantOut: "WARNING: knowledge index failed: disk is full"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			root, wt := filepath.Join(base, "repo"), filepath.Join(base, "wt")
			write := func(rel, content string) {
				t.Helper()
				file := filepath.Join(root, filepath.FromSlash(rel))
				if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			write(".gitignore", ".nightgauge/knowledge/\n")
			gittest.Run(t, root, "init", "-q", "-b", "main")
			gittest.SetConfig(t, root, "user.email", "test@test", "user.name", "test")
			gittest.Run(t, root, "add", ".gitignore")
			write(".nightgauge/config.yaml", tc.config)
			if !tc.uncommitted {
				gittest.Run(t, root, "add", ".nightgauge/config.yaml")
			}
			gittest.Run(t, root, "commit", "-q", "-m", "initial")
			if !tc.noKnowledge {
				write(".nightgauge/knowledge/features/42-x/PRD.md", "# PRD\n")
			}
			gittest.Run(t, root, "worktree", "add", "-q", wt, "-b", "feat/42-x")

			if tc.mainConfig != "" {
				write(".nightgauge/config.yaml", tc.mainConfig)
			}

			// HEAD and the full status, staged set included, of both checkouts.
			state := func() string {
				t.Helper()
				var sb strings.Builder
				for _, dir := range []string{root, wt} {
					for _, args := range [][]string{{"rev-parse", "HEAD"}, {"status", "--porcelain"}} {
						sb.WriteString(gittest.Run(t, dir, args...) + "\n")
					}
				}
				return sb.String()
			}
			before := state()

			cmd := exec.Command("bash", "-c", block)
			cmd.Dir = wt
			if tc.fromMain {
				cmd.Dir = root
			}
			cmd.Env = []string{
				"PATH=" + path,
				"HOME=" + t.TempDir(),
				"BINARY=" + tc.binary,
				"ISSUE_NUMBER=42",
				"ISSUE_CLOSED=true",
			}
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("block failed: %v\n%s", err, out)
			}

			_, statErr := os.Stat(filepath.Join(root, ".nightgauge", "knowledge", "index.md"))
			if wrote := statErr == nil; wrote != tc.wantIndex {
				t.Errorf("index.md written = %v, want %v\n%s", wrote, tc.wantIndex, out)
			}
			if _, err := os.Stat(filepath.Join(wt, ".nightgauge", "knowledge")); err == nil {
				t.Error("a knowledge directory appeared in the worktree")
			}
			if after := state(); after != before {
				t.Errorf("git state changed\nbefore:\n%s\nafter:\n%s", before, after)
			}
			if tc.wantOut == "" {
				if strings.Contains(strings.ToLower(string(out)), "knowledge index") {
					t.Errorf("the step printed output:\n%s", out)
				}
			} else if !strings.Contains(string(out), tc.wantOut) {
				t.Errorf("output lacks %q:\n%s", tc.wantOut, out)
			}
		})
	}
}

// The planning skill's listing must not rewrite a tracked index (#4401).
func TestPlanningKnowledgeListing_PassesSkipIfTracked(t *testing.T) {
	const rel = "skills/nightgauge-feature-planning/_includes/knowledge-recall.md"
	data, err := os.ReadFile(filepath.Join("..", "..", filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, line := range strings.Split(string(data), "\n") {
		if strings.Contains(line, "}\" knowledge index ") {
			found++
			if !strings.Contains(line, " --skip-if-tracked ") {
				t.Errorf("knowledge index runs without --skip-if-tracked: %s", line)
			}
		}
	}
	if found == 0 {
		t.Fatalf("no knowledge index call found in %s", rel)
	}
}
