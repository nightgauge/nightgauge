package skillrender

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/gittest"
)

// pr-merge's Steps 7.2.5 and 7.2.6 write to the knowledge base, so they are
// skipped where git tracks it, as `nightgauge knowledge tracked` answers for
// the run's checkout or the main one (#4401).
func TestPostMergeKnowledge_SkippedWhenTracked(t *testing.T) {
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
	block = block[start:end]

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
  'knowledge regenerate-index') echo '{"ok":true,"total_entries":1}' ;;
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
				"knowledge prune-empty":      "Skipping knowledge prune: git tracks",
				"knowledge regenerate-index": "Skipping knowledge index: git tracks",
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
