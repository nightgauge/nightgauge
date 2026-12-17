package orchestrator

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/nightgauge/nightgauge/internal/ci"
	"github.com/nightgauge/nightgauge/internal/gittest"
	"github.com/nightgauge/nightgauge/internal/orchestrator/gates"
)

// postStageGitChecks runs the read-only git checks the scheduler repeats after
// every stage: the protected-path gate, the relax gate's base diff, the
// dev-ground-truth/test-execution base diff and the exit record's stash list.
func postStageGitChecks(t *testing.T, ws string) gates.GateResult {
	t.Helper()
	res := gates.CheckProtectedPaths(ws)
	_ = changedFilesAgainstBase(ws)
	_, _ = ci.ChangedFilesAgainstDefaultBaseResolved(ws)
	_ = unreclaimedStashesFor(ws, 4192)
	return res
}

// TestPostStageGitChecksSpawnOncePerWorkspaceState pins #4192: on an unchanged
// workspace the per-stage git checks spawn `diff --name-only`, `status`,
// `ls-files` and `stash list` once in total, not once per stage per caller;
// a commit between stages costs exactly one new diff that sees the commit; and
// a staged protected-path edit is still caught.
//
// Serial: gittest.CountSpawns rewrites PATH with t.Setenv.
func TestPostStageGitChecksSpawnOncePerWorkspaceState(t *testing.T) {
	ws, _ := gittest.ClonedRepo(t)
	boundary := filepath.Join(ws, ".github", "publication-boundary.yaml")
	if err := os.MkdirAll(filepath.Dir(boundary), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(boundary, []byte("allow: []\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, ws, "add", ".")
	gittest.Run(t, ws, "commit", "-q", "-m", "boundary")
	gittest.Run(t, ws, "push", "-q", "origin", "main")
	gittest.Run(t, ws, "checkout", "-q", "-b", "feat/4192-x")

	spawns := gittest.CountSpawns(t)
	stages := []string{"issue-pickup", "feature-planning", "feature-dev", "feature-validate", "pr-create", "pr-merge"}
	for _, stage := range stages {
		if res := postStageGitChecks(t, ws); !res.Passed {
			t.Fatalf("%s: clean workspace failed the protected-path gate: %s", stage, res.Reason)
		}
	}
	for _, shape := range [][]string{
		{"diff", "--name-only"},
		{"status", "--porcelain=v1"},
		{"ls-files", "-v"},
		{"stash", "list"},
	} {
		if n := spawns.Count(shape...); n != 1 {
			t.Errorf("git %v spawned %d times across %d stages on unchanged state, want 1", shape, n, len(stages))
		}
	}

	if err := os.WriteFile(filepath.Join(ws, "added.go"), []byte("package x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, ws, "add", "added.go")
	gittest.Run(t, ws, "commit", "-q", "-m", "added")
	before := spawns.Count("diff", "--name-only")
	postStageGitChecks(t, ws)
	if n := spawns.Count("diff", "--name-only") - before; n != 1 {
		t.Errorf("stage after a commit spawned %d diffs, want 1", n)
	}
	if files := changedFilesAgainstBase(ws); len(files) != 1 || files[0] != "added.go" {
		t.Errorf("diff after a commit = %v, want [added.go]", files)
	}

	if err := os.WriteFile(boundary, []byte("allow: [all]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, ws, "add", boundary)
	if res := postStageGitChecks(t, ws); res.Passed {
		t.Fatal("staged edit to the publication-boundary allowlist passed the protected-path gate")
	}
}
