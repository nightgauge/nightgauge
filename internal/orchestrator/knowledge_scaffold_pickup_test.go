package orchestrator

import (
	"context"
	"encoding/json"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/gittest"
	"github.com/nightgauge/nightgauge/internal/orchestrator/stages"
	"github.com/nightgauge/nightgauge/pkg/types"

	"github.com/nightgauge/nightgauge/internal/layout/layouttest"
)

// Knowledge scaffolding at pickup (#1205).
//
// The scaffold used to be ~100 lines of bash in the issue-pickup skill that
// called `nightgauge knowledge scaffold` from the stage's cwd. On the scheduler
// path that cwd is the run's WORKTREE, so the PRD and decisions landed in
// <worktree>/.nightgauge/knowledge/ — gitignored, and deleted with the worktree
// at reclamation. Every later reader found nothing, and this workspace's root
// knowledge base still ended at 390- after hundreds of runs.
//
// The distinction between the main checkout and a linked worktree IS the bug,
// so the fixture builds a real one rather than two unrelated temp directories:
// against two plain directories the broken and fixed code are indistinguishable.

// worktreeFixture returns (mainCheckout, linkedWorktree) for a real repo.
func worktreeFixture(t *testing.T) (string, string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve temp dir: %v", err)
	}
	root := filepath.Join(base, "repo")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "init", "-b", "main")
	gittest.SetConfig(t, root, "user.email", "test@test", "user.name", "test")
	if err := os.WriteFile(filepath.Join(root, "README"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", ".")
	gittest.Run(t, root, "commit", "-m", "initial")
	wt := filepath.Join(root, ".worktrees", "issue-1205")
	gittest.Run(t, root, "worktree", "add", wt, "-b", "fix/1205-work")
	return root, wt
}

// writeKnowledgeConfig writes .nightgauge/config.yaml with the given flags.
func writeKnowledgeConfig(t *testing.T, root string, enabled, autoScaffold bool) {
	t.Helper()
	writeScopedKnowledgeConfig(t, root, enabled, autoScaffold, false)
}

func writeScopedKnowledgeConfig(t *testing.T, root string, enabled, autoScaffold, workspaceScoped bool) {
	t.Helper()
	dir := filepath.Join(root, ".nightgauge")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// owner/repo are required by config.Load — a knowledge-only stanza does
	// not parse, and a nil cfg would make every assertion below vacuous.
	body := "owner: nightgauge\nrepo: nightgauge\n"
	body += "knowledge:\n"
	body += "  enabled: " + boolLit(enabled) + "\n"
	body += "  auto_scaffold: " + boolLit(autoScaffold) + "\n"
	body += "  workspace_scoped: " + boolLit(workspaceScoped) + "\n"
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func boolLit(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

// writeWorktreeContextFile plants issue-N.json INSIDE the worktree — where the
// pickup skill actually writes it on a worktree-isolated run (#994) — and
// nothing at the root, so a root-only stamp cannot pass by accident.
func writeWorktreeContextFile(t *testing.T, worktree string, issue int) string {
	t.Helper()
	dir := layouttest.PipelineDir(t, worktree)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "issue-"+strconv.Itoa(issue)+".json")
	body := `{"schema_version":"1.5","issue_number":` + strconv.Itoa(issue) + `,"knowledge_path":null}`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestScaffoldKnowledgeAtPickup_LandsAtCanonicalRootNotTheWorktree(t *testing.T) {
	t.Parallel()

	root, wt := worktreeFixture(t)
	writeKnowledgeConfig(t, root, true, true)
	contextPath := writeWorktreeContextFile(t, wt, 1205)

	s := &Scheduler{}
	item := types.BoardItem{Number: 1205, Title: "scaffold lands in the run worktree", Repo: "nightgauge"}
	// workspaceRoot is deliberately the WORKTREE: that is what the scheduler
	// passes on a worktree-isolated run, and passing the root here would
	// exercise a path the bug never took.
	s.scaffoldKnowledgeAtPickup(wt, wt, item)

	rootDirs, _ := filepath.Glob(filepath.Join(root, ".nightgauge", "knowledge", "features", "1205-*"))
	if len(rootDirs) != 1 {
		t.Fatalf("knowledge base at the canonical root = %v, want exactly one 1205-* directory", rootDirs)
	}
	for _, name := range []string{"PRD.md", "decisions.md"} {
		if _, err := os.Stat(filepath.Join(rootDirs[0], name)); err != nil {
			t.Errorf("%s missing from the scaffold: %v", name, err)
		}
	}

	// Nothing in the worktree. This is the assertion that goes red when the
	// MainCheckoutRoot call is removed.
	wtDirs, _ := filepath.Glob(filepath.Join(wt, ".nightgauge", "knowledge", "features", "1205-*"))
	if len(wtDirs) != 0 {
		t.Errorf("scaffold landed in the worktree at %v — it is reclaimed with the "+
			"worktree after merge, which is exactly #1205", wtDirs)
	}

	// knowledge_path must be stamped into the WORKTREE-resident context file,
	// and must be absolute: the stages read it from the worktree while the
	// sidebar and retro read it from the root, and only an absolute path is
	// correct from both.
	raw, err := os.ReadFile(contextPath)
	if err != nil {
		t.Fatalf("read context file: %v", err)
	}
	var ctxData map[string]interface{}
	if err := json.Unmarshal(raw, &ctxData); err != nil {
		t.Fatalf("parse context file: %v", err)
	}
	kp, _ := ctxData["knowledge_path"].(string)
	if kp == "" {
		t.Fatal("knowledge_path was not stamped into the context file")
	}
	if !filepath.IsAbs(kp) {
		t.Errorf("knowledge_path = %q, want an absolute path", kp)
	}
	if kp != rootDirs[0] {
		t.Errorf("knowledge_path = %q, want the root-anchored scaffold %q", kp, rootDirs[0])
	}
	if _, err := os.Stat(filepath.Join(kp, "PRD.md")); err != nil {
		t.Errorf("knowledge_path does not resolve to a readable PRD: %v", err)
	}
	// The context file must still be valid JSON with its other fields intact.
	if got, _ := ctxData["schema_version"].(string); got != "1.5" {
		t.Errorf("schema_version = %q after stamping, want 1.5 — the rewrite "+
			"must patch one field, not replace the document", got)
	}
}

func TestScaffoldKnowledgeAtPickup_AutoScaffoldFalseDoesNothing(t *testing.T) {
	t.Parallel()

	root, wt := worktreeFixture(t)
	writeKnowledgeConfig(t, root, true, false)
	contextPath := writeWorktreeContextFile(t, wt, 1205)

	s := &Scheduler{}
	s.scaffoldKnowledgeAtPickup(wt, wt, types.BoardItem{Number: 1205, Title: "t", Repo: "nightgauge"})

	if dirs, _ := filepath.Glob(filepath.Join(root, ".nightgauge", "knowledge", "features", "1205-*")); len(dirs) != 0 {
		t.Errorf("auto_scaffold=false still scaffolded %v", dirs)
	}
	raw, _ := os.ReadFile(contextPath)
	var ctxData map[string]interface{}
	_ = json.Unmarshal(raw, &ctxData)
	if kp, _ := ctxData["knowledge_path"].(string); kp != "" {
		t.Errorf("auto_scaffold=false stamped knowledge_path = %q, want none", kp)
	}
}

func TestScaffoldKnowledgeAtPickup_KnowledgeDisabledDoesNothing(t *testing.T) {
	t.Parallel()

	root, wt := worktreeFixture(t)
	// enabled=false with auto_scaffold=true: the gate is the parent flag, so a
	// project that opted out gets nothing written into its tree.
	writeKnowledgeConfig(t, root, false, true)
	writeWorktreeContextFile(t, wt, 1205)

	s := &Scheduler{}
	s.scaffoldKnowledgeAtPickup(wt, wt, types.BoardItem{Number: 1205, Title: "t", Repo: "nightgauge"})

	if dirs, _ := filepath.Glob(filepath.Join(root, ".nightgauge", "knowledge", "features", "1205-*")); len(dirs) != 0 {
		t.Errorf("knowledge.enabled=false still scaffolded %v", dirs)
	}
}

// A second pickup of the same issue (a retry, a re-dispatch) must not fail or
// duplicate — and must still stamp the path, since the first run's context file
// is gone with its worktree.
func TestScaffoldKnowledgeAtPickup_IsIdempotent(t *testing.T) {
	t.Parallel()

	root, wt := worktreeFixture(t)
	writeKnowledgeConfig(t, root, true, true)
	contextPath := writeWorktreeContextFile(t, wt, 1205)

	s := &Scheduler{}
	item := types.BoardItem{Number: 1205, Title: "scaffold lands in the run worktree", Repo: "nightgauge"}
	s.scaffoldKnowledgeAtPickup(wt, wt, item)
	s.scaffoldKnowledgeAtPickup(wt, wt, item)

	dirs, _ := filepath.Glob(filepath.Join(root, ".nightgauge", "knowledge", "features", "1205-*"))
	if len(dirs) != 1 {
		t.Fatalf("after two pickups: %v, want exactly one directory", dirs)
	}
	raw, _ := os.ReadFile(contextPath)
	var ctxData map[string]interface{}
	_ = json.Unmarshal(raw, &ctxData)
	if kp, _ := ctxData["knowledge_path"].(string); kp != dirs[0] {
		t.Errorf("knowledge_path = %q after a rerun, want %q", kp, dirs[0])
	}
}

// No context file (the pickup skill has not written it yet, or the run was
// interrupted) must not lose the scaffold or panic — it is an enrichment.
func TestScaffoldKnowledgeAtPickup_MissingContextFileIsNonFatal(t *testing.T) {
	t.Parallel()

	root, wt := worktreeFixture(t)
	writeKnowledgeConfig(t, root, true, true)

	s := &Scheduler{}
	s.scaffoldKnowledgeAtPickup(wt, wt, types.BoardItem{Number: 1205, Title: "t", Repo: "nightgauge"})

	if dirs, _ := filepath.Glob(filepath.Join(root, ".nightgauge", "knowledge", "features", "1205-*")); len(dirs) != 1 {
		t.Errorf("scaffold = %v with no context file to stamp, want it created anyway", dirs)
	}
}

// optInKnowledge makes the checkout at dir track its knowledge base.
func optInKnowledge(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, ".nightgauge"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".nightgauge", ".gitignore"),
		[]byte("/*\n!/knowledge/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// The workspace seed is skipped when git tracks the knowledge base at the
// workspace root, and only then (#4401).
func TestScaffoldKnowledgeAtPickup_WorkspaceSeedRespectsTrackedKnowledge(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name         string
		repoTracked  bool
		parentMarker bool // the workspace root is the repository's parent directory
		parentRepo   bool // and that parent is itself an opted-in repository
		wantSeed     bool
	}{
		{name: "opted-in repository", repoTracked: true},
		{name: "default repository", wantSeed: true},
		{name: "opted-in repository, workspace root outside git", repoTracked: true, parentMarker: true, wantSeed: true},
		{name: "default repository, opted-in workspace root", parentMarker: true, parentRepo: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root, wt := worktreeFixture(t)
			writeScopedKnowledgeConfig(t, root, true, true, true)
			writeWorktreeContextFile(t, wt, 1205)
			if tc.repoTracked {
				optInKnowledge(t, root)
			}
			wsRoot := root
			if tc.parentMarker {
				wsRoot = filepath.Dir(root)
			}
			if tc.parentRepo {
				gittest.Run(t, wsRoot, "init", "-b", "main")
				optInKnowledge(t, wsRoot)
			}
			marker := filepath.Join(wsRoot, ".vscode", "nightgauge-workspace.yaml")
			if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(marker, []byte("repositories: []\n"), 0o644); err != nil {
				t.Fatal(err)
			}

			(&Scheduler{}).scaffoldKnowledgeAtPickup(wt, wt, types.BoardItem{Number: 1205, Title: "t", Repo: "nightgauge"})

			for _, category := range []string{"product", "cross-repo", "architecture"} {
				_, err := os.Stat(filepath.Join(wsRoot, ".nightgauge", "knowledge", category))
				if seeded := err == nil; seeded != tc.wantSeed {
					t.Errorf("%s/ seeded = %v, want %v", category, seeded, tc.wantSeed)
				}
			}
			if dirs, _ := filepath.Glob(filepath.Join(root, ".nightgauge", "knowledge", "features", "1205-*")); len(dirs) != 1 {
				t.Errorf("issue directory = %v, want it scaffolded either way", dirs)
			}
		})
	}
}

// Pickup followed by the pr-create commit, in both kinds of repository (#4276).
// Opted in, the knowledge ends up on the issue's branch and the primary checkout
// stays clean. By default everything stays in the primary checkout, ignored.
//
// Serial: sets PATH.
func TestKnowledgeReachesTheIssueBranch(t *testing.T) {
	const branch = "feat/4276-work"
	for _, tc := range []struct {
		name, rules string
		tracked     bool
	}{
		{"opted-in repository", "/*\n!/.gitignore\n!/config.yaml\n!/knowledge/\n", true},
		{"default repository", "/*\n!/.gitignore\n!/config.yaml\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			root := filepath.Join(base, "repo")
			if err := os.Mkdir(root, 0o755); err != nil {
				t.Fatal(err)
			}
			gittest.InitRepo(t, root, "-q", "-b", "main")
			gittest.SetConfig(t, root, "user.email", "test@test", "user.name", "test", "commit.gpgsign", "false")
			writeKnowledgeConfig(t, root, true, true)
			if err := os.WriteFile(filepath.Join(root, ".nightgauge", ".gitignore"), []byte(tc.rules), 0o644); err != nil {
				t.Fatal(err)
			}
			gittest.Run(t, root, "add", "-A")
			gittest.Run(t, root, "commit", "-q", "-m", "initial")
			wt := filepath.Join(base, "issue-4276")
			gittest.Run(t, root, "worktree", "add", "-q", wt, "-b", branch)

			contextPath := filepath.Join(layouttest.PipelineDir(t, wt), "issue-4276.json")
			if err := os.MkdirAll(filepath.Dir(contextPath), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(contextPath, []byte(`{"issue_number":4276,"title":"t","branch":"`+branch+
				`","base_branch":"main","knowledge_path":null}`), 0o644); err != nil {
				t.Fatal(err)
			}

			(&Scheduler{}).scaffoldKnowledgeAtPickup(root, wt,
				types.BoardItem{Number: 4276, Title: "t", Repo: "nightgauge"})

			owner, bystander := root, wt
			if tc.tracked {
				owner, bystander = wt, root
			}
			issueDirs := func(dir string) []string {
				found, _ := filepath.Glob(filepath.Join(dir, ".nightgauge", "knowledge", "features", "4276-*"))
				return found
			}
			dirs := issueDirs(owner)
			if len(dirs) != 1 {
				t.Fatalf("issue directories in %s = %v, want one", owner, dirs)
			}
			if got := issueDirs(bystander); len(got) != 0 {
				t.Errorf("issue directory also created in %s: %v", bystander, got)
			}
			raw, err := os.ReadFile(contextPath)
			if err != nil {
				t.Fatal(err)
			}
			var stamped struct {
				KnowledgePath string `json:"knowledge_path"`
			}
			if err := json.Unmarshal(raw, &stamped); err != nil {
				t.Fatal(err)
			}
			if stamped.KnowledgePath != dirs[0] {
				t.Errorf("knowledge_path = %q, want %q", stamped.KnowledgePath, dirs[0])
			}

			if err := os.WriteFile(filepath.Join(wt, "work.txt"), []byte("work\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			gittest.Run(t, wt, "add", "work.txt")
			gittest.Run(t, wt, "commit", "-q", "-m", "work")

			// Only git on PATH: a gitleaks on the machine must not decide this test.
			git, err := exec.LookPath("git")
			if err != nil {
				t.Fatal(err)
			}
			bin := t.TempDir()
			if err := os.WriteFile(filepath.Join(bin, "git"),
				[]byte("#!/bin/sh\nexec '"+git+"' \"$@\"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin)

			// Without a PR client the runner stops after the knowledge commit.
			if _, err := stages.NewDeterministicPRCreateRunner().WithGitClient(stages.NewExecGitClient()).
				Run(context.Background(), 4276, "nightgauge/nightgauge", wt); err != nil {
				t.Fatal(err)
			}

			if out := gittest.Run(t, root, "status", "--porcelain", "--untracked-files=all", "--",
				".nightgauge/knowledge"); strings.TrimSpace(out) != "" {
				t.Errorf("the primary checkout has uncommitted knowledge:\n%s", out)
			}
			tree := gittest.Run(t, root, "ls-tree", "-r", "--name-only", branch)
			if got := strings.Contains(tree, filepath.Base(dirs[0])+"/PRD.md"); got != tc.tracked {
				t.Errorf("PRD.md on %s = %v, want %v:\n%s", branch, got, tc.tracked, tree)
			}
			wantCommits := "1"
			if tc.tracked {
				wantCommits = "2"
			}
			if got := strings.TrimSpace(gittest.Run(t, root, "rev-list", "--count", "main.."+branch)); got != wantCommits {
				t.Errorf("commits on %s = %s, want %s", branch, got, wantCommits)
			}
		})
	}
}

// A draft written before pickup, under the title the issue had then (#4393).
func TestScaffoldKnowledgeAtPickup_CarriesTheDraft(t *testing.T) {
	t.Parallel()

	const draft = "the draft"
	item := types.BoardItem{Number: 1205, Title: "new title", Repo: "nightgauge"}
	issueDirs := func(root string) []string {
		dirs, _ := filepath.Glob(filepath.Join(root, ".nightgauge", "knowledge", "*", "1205-*"))
		return dirs
	}
	setup := func(t *testing.T, tracked, enabled bool) (root, wt string) {
		t.Helper()
		root, wt = worktreeFixture(t)
		writeKnowledgeConfig(t, root, enabled, true)
		if tracked {
			optInKnowledge(t, root)
			optInKnowledge(t, wt)
		}
		dir := filepath.Join(root, ".nightgauge", "knowledge", "features", "1205-old-title")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "PRD.md"), []byte(draft), 0o644); err != nil {
			t.Fatal(err)
		}
		return root, wt
	}
	// pickup runs it and checks that owner has the issue's one directory, that
	// knowledge_path names it, and that its PRD is the draft or not.
	pickup := func(t *testing.T, root, wt, owner string, wantDraft bool) {
		t.Helper()
		contextPath := writeWorktreeContextFile(t, wt, 1205)
		(&Scheduler{}).scaffoldKnowledgeAtPickup(root, wt, item)
		dirs := issueDirs(owner)
		if len(dirs) != 1 {
			t.Fatalf("issue directories in %s = %v, want one", owner, dirs)
		}
		var stamped struct {
			KnowledgePath string `json:"knowledge_path"`
		}
		raw, err := os.ReadFile(contextPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &stamped); err != nil {
			t.Fatal(err)
		}
		if stamped.KnowledgePath != dirs[0] {
			t.Errorf("knowledge_path = %q, want %q", stamped.KnowledgePath, dirs[0])
		}
		prd, err := os.ReadFile(filepath.Join(dirs[0], "PRD.md"))
		if err != nil {
			t.Fatal(err)
		}
		if got := string(prd) == draft; got != wantDraft {
			t.Errorf("PRD.md is the draft = %v, want %v:\n%s", got, wantDraft, prd)
		}
	}

	t.Run("retitled issue, then a retry in a new worktree", func(t *testing.T) {
		t.Parallel()
		root, wt := setup(t, true, true)
		pickup(t, root, wt, wt, true)
		if dirs := issueDirs(root); len(dirs) != 0 {
			t.Errorf("the primary checkout still has %v", dirs)
		}

		gittest.Run(t, root, "worktree", "remove", "--force", wt)
		gittest.Run(t, root, "worktree", "add", wt, "-b", "fix/1205-retry")
		optInKnowledge(t, wt)
		pickup(t, root, wt, wt, true)
	})

	t.Run("a failed save still scaffolds and keeps the draft", func(t *testing.T) {
		t.Parallel()
		root, wt := setup(t, true, true)
		state := layouttest.PipelineDir(t, root)
		if err := os.MkdirAll(state, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(state, "knowledge-drafts"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		pickup(t, root, wt, wt, false)
		if dirs := issueDirs(root); len(dirs) != 1 {
			t.Errorf("draft in the primary checkout = %v, want it kept", dirs)
		}
	})

	t.Run("default repository uses the draft in place", func(t *testing.T) {
		t.Parallel()
		root, wt := setup(t, false, true)
		pickup(t, root, wt, root, true)
		if dirs := issueDirs(wt); len(dirs) != 0 {
			t.Errorf("the worktree got %v", dirs)
		}
	})

	t.Run("knowledge disabled moves nothing", func(t *testing.T) {
		t.Parallel()
		root, wt := setup(t, true, false)
		(&Scheduler{}).scaffoldKnowledgeAtPickup(root, wt, item)
		if got := append(issueDirs(root), issueDirs(wt)...); len(got) != 1 || !strings.HasPrefix(got[0], root) ||
			strings.HasPrefix(got[0], wt) {
			t.Errorf("issue directories = %v, want only the draft in %s", got, root)
		}
	})
}

// A failed carry is logged (#4393).
//
// Serial: redirects the process-global logger.
func TestScaffoldKnowledgeAtPickup_LogsAFailedCarry(t *testing.T) {
	root, wt := worktreeFixture(t)
	writeKnowledgeConfig(t, root, true, true)
	optInKnowledge(t, wt)
	if err := os.WriteFile(filepath.Join(root, ".git", "index"), []byte("broken"), 0o644); err != nil {
		t.Fatal(err)
	}
	var logs strings.Builder
	old := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(old) })
	(&Scheduler{}).scaffoldKnowledgeAtPickup(root, wt, types.BoardItem{Number: 1205, Title: "t", Repo: "nightgauge"})
	if !strings.Contains(logs.String(), "#1205: knowledge draft not carried over") {
		t.Errorf("the failure was not logged:\n%s", logs.String())
	}
}
