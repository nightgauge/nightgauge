package git

import (
	"bytes"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/gittest"
)

const knowledgeFile4434 = ".nightgauge/knowledge/features/4434-x/PRD.md"

// token4434 is a token gitleaks' default rules detect, assembled at run time so
// this source file does not trip scanners.
func token4434() string { return "ghp_" + "aB3dE5fG7hJ9kL1mN3pQ5rS7tU9vW1xY3zA5" }

func requireGitleaks(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("gitleaks"); err != nil {
		t.Skip("gitleaks not installed")
	}
}

// commitObjects lists every commit in the object database, reachable or not.
func commitObjects(t *testing.T, dir string) string {
	t.Helper()
	var commits []string
	for _, line := range strings.Split(gitExecTest(t, dir, "cat-file", "--batch-all-objects", "--batch-check"), "\n") {
		if strings.Contains(line, " commit ") {
			commits = append(commits, line)
		}
	}
	return strings.Join(commits, "\n")
}

// assertResetRefused runs ResetPipeline and checks that it refused without
// creating a commit or touching the file at rel.
func assertResetRefused(t *testing.T, svc *Service, dir, rel string) error {
	t.Helper()
	want, err := os.ReadFile(filepath.Join(dir, rel))
	if err != nil {
		t.Fatal(err)
	}
	before, head := commitObjects(t, dir), gitExecTest(t, dir, "rev-parse", "HEAD")
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)

	resetErr := svc.ResetPipeline()
	if resetErr == nil {
		t.Fatal("ResetPipeline succeeded, want a refusal")
	}
	if !strings.Contains(resetErr.Error(), "refusing to hard-reset") {
		t.Errorf("error does not say the reset was refused: %v", resetErr)
	}
	if left, _ := filepath.Glob(filepath.Join(tmp, "nightgauge-staged-scan-*")); len(left) != 0 {
		t.Errorf("scratch object directories were left behind: %v", left)
	}
	if strings.Contains(resetErr.Error(), token4434()) {
		t.Error("the error repeats the secret")
	}
	if got := gitExecTest(t, dir, "rev-parse", "HEAD"); got != head {
		t.Errorf("HEAD moved from %s to %s", head, got)
	}
	if after := commitObjects(t, dir); after != before {
		t.Errorf("a commit object was created:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	if out := gitExecTest(t, dir, "log", "--all", "--text", "-p"); strings.Contains(out, token4434()) {
		t.Error("a commit holds the secret")
	}
	if out := gitExecTest(t, dir, "branch", "--list", "nightgauge-checkpoint-*"); strings.TrimSpace(out) != "" {
		t.Errorf("checkpoint branch exists: %s", out)
	}
	if got, err := os.ReadFile(filepath.Join(dir, rel)); err != nil || !bytes.Equal(got, want) {
		t.Errorf("the refused work changed on disk: err=%v", err)
	}
	return resetErr
}

// resetLayouts4434 are the checkouts a reset runs in. The first reaches
// commitAll through the recorded handoff, the others through the checkpoint.
var resetLayouts4434 = []struct {
	name    string
	subject string
	open    func(t *testing.T) (*Service, string)
}{
	{"recorded deliverable", "preserve unlanded deliverable", func(t *testing.T) (*Service, string) {
		svc, dir := setupTestRepoNamed(t, "checkout")
		checkoutNewBranchTest(t, svc, "feat/4434-x")
		writeDevHandoff(t, dir, 4434, `{"files_changed":{"created":["`+knowledgeFile4434+`"],"modified":[]}}`)
		return svc, dir
	}},
	{"checkpoint", "checkpoint uncommitted work", func(t *testing.T) (*Service, string) {
		svc, dir := setupTestRepoNamed(t, "checkout")
		checkoutNewBranchTest(t, svc, "temp-pre-push-3")
		return svc, dir
	}},
	{"detached HEAD", "checkpoint uncommitted work", func(t *testing.T) (*Service, string) {
		svc, dir := setupTestRepoNamed(t, "checkout")
		detachHeadTest(t, svc)
		return svc, dir
	}},
	{"linked worktree", "checkpoint uncommitted work", func(t *testing.T) (*Service, string) {
		_, main := setupTestRepoNamed(t, "checkout")
		dir := filepath.Join(t.TempDir(), "linked")
		gittest.Run(t, main, "worktree", "add", "-q", "--detach", dir)
		svc, err := NewService(dir)
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		return svc, dir
	}},
}

func TestResetPipeline_RefusesStagedSecret(t *testing.T) {
	requireGitleaks(t)
	for _, tc := range resetLayouts4434 {
		t.Run(tc.name, func(t *testing.T) {
			svc, dir := tc.open(t)
			writeFileTest(t, dir, knowledgeFile4434, "token = "+token4434()+"\n")
			err := assertResetRefused(t, svc, dir, knowledgeFile4434)
			if !strings.Contains(err.Error(), "gitleaks reports") {
				t.Errorf("error does not name the finding: %v", err)
			}
		})
	}
}

// A tree can mark its own files `-diff`, which hides their text from a plain
// git diff; the shared gitleaks invocation must still see it (#3828).
func TestResetPipeline_RefusesSecretHiddenByAttributes(t *testing.T) {
	requireGitleaks(t)
	svc, dir := setupTestRepoNamed(t, "checkout")
	writeFileTest(t, dir, ".gitattributes", "*.md -diff\n")
	writeFileTest(t, dir, knowledgeFile4434, "token = "+token4434()+"\n")
	err := assertResetRefused(t, svc, dir, knowledgeFile4434)
	if !strings.Contains(err.Error(), "gitleaks reports") {
		t.Errorf("error does not name the finding: %v", err)
	}
}

func TestResetPipeline_CommitsCleanKnowledgeFile(t *testing.T) {
	requireGitleaks(t)
	for _, tc := range resetLayouts4434 {
		t.Run(tc.name, func(t *testing.T) {
			svc, dir := tc.open(t)
			const body = "# PRD\n\nNothing secret here.\n"
			writeFileTest(t, dir, knowledgeFile4434, body)
			if err := svc.ResetPipeline(); err != nil {
				t.Fatalf("ResetPipeline: %v", err)
			}
			if got := gitExecTest(t, dir, "show", "HEAD:"+knowledgeFile4434); got != body {
				t.Errorf("recovery commit holds %q, want %q", got, body)
			}
			if got := gitExecTest(t, dir, "log", "-1", "--format=%s"); !strings.Contains(got, tc.subject) {
				t.Errorf("subject = %q, want it to contain %q", got, tc.subject)
			}
		})
	}
}

// On an unborn branch the staged tree is a root commit, whose patch
// log.showRoot=false would hide from the scan.
func TestCommitAll_UnbornHead(t *testing.T) {
	requireGitleaks(t)
	open := func(t *testing.T) (*Service, string) {
		dir := gittest.InitRepo(t, t.TempDir(), "-q", "-b", "main")
		gittest.SetConfig(t, dir, "log.showRoot", "false")
		svc, err := NewService(dir)
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		return svc, dir
	}
	t.Run("secret", func(t *testing.T) {
		svc, dir := open(t)
		writeFileTest(t, dir, knowledgeFile4434, "token = "+token4434()+"\n")
		if err := svc.commitAll("rescue"); err == nil || !strings.Contains(err.Error(), "gitleaks reports") {
			t.Errorf("commitAll err = %v, want a finding", err)
		}
		if got := commitObjects(t, dir); got != "" {
			t.Errorf("commit objects exist: %s", got)
		}
	})
	t.Run("clean", func(t *testing.T) {
		svc, dir := open(t)
		writeFileTest(t, dir, knowledgeFile4434, "# PRD\n")
		if err := svc.commitAll("rescue"); err != nil {
			t.Fatalf("commitAll: %v", err)
		}
		gitExecTest(t, dir, "cat-file", "-e", "HEAD:"+knowledgeFile4434)
	})
}

// Only the staged changes are judged: a secret already in the history must not
// block every later reset.
func TestResetPipeline_IgnoresSecretAlreadyInHistory(t *testing.T) {
	requireGitleaks(t)
	svc, dir := setupTestRepoNamed(t, "checkout")
	writeFileTest(t, dir, "old.txt", "token = "+token4434()+"\n")
	gitExecTest(t, dir, "add", "-A")
	gitExecTest(t, dir, "commit", "-q", "-m", "old secret")
	writeFileTest(t, dir, knowledgeFile4434, "# PRD\n")
	if err := svc.ResetPipeline(); err != nil {
		t.Fatalf("ResetPipeline: %v", err)
	}
	gitExecTest(t, dir, "cat-file", "-e", "HEAD:"+knowledgeFile4434)
}

// The refusal tells the operator to add a false positive to .gitleaksignore.
// The scan commit has a new hash each time, so the entry has no commit part.
func TestResetPipeline_GitleaksignoreClearsRefusal(t *testing.T) {
	requireGitleaks(t)
	svc, dir := setupTestRepoNamed(t, "checkout")
	writeFileTest(t, dir, knowledgeFile4434, "token = "+token4434()+"\n")
	assertResetRefused(t, svc, dir, knowledgeFile4434)
	writeFileTest(t, dir, ".gitleaksignore", knowledgeFile4434+":github-pat:1\n")
	if err := svc.ResetPipeline(); err != nil {
		t.Fatalf("ResetPipeline after the ignore entry: %v", err)
	}
	gitExecTest(t, dir, "cat-file", "-e", "HEAD:"+knowledgeFile4434)
}

func writeScript(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestResetPipeline_RefusesWhenScanFails(t *testing.T) {
	svc, dir := setupTestRepoNamed(t, "checkout")
	writeFileTest(t, dir, knowledgeFile4434, "# PRD\n")
	bin := t.TempDir()
	// A partial run may print the secret; the error must not repeat it.
	writeScript(t, bin, "gitleaks", "echo 'partial: "+token4434()+"'; exit 2")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	err := assertResetRefused(t, svc, dir, knowledgeFile4434)
	if !strings.Contains(err.Error(), "could not run") {
		t.Errorf("error does not say the scan failed: %v", err)
	}
}

func TestResetPipeline_CommitsUnscannedWithoutGitleaks(t *testing.T) {
	svc, dir := setupTestRepoNamed(t, "checkout")
	writeFileTest(t, dir, knowledgeFile4434, "# PRD\n")
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	writeScript(t, bin, "git", `exec "`+git+`" "$@"`)
	t.Setenv("PATH", bin)
	var logged bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(prev) })

	if err := svc.ResetPipeline(); err != nil {
		t.Fatalf("ResetPipeline: %v", err)
	}
	gitExecTest(t, dir, "cat-file", "-e", "HEAD:"+knowledgeFile4434)
	if !strings.Contains(logged.String(), "without a secret scan") {
		t.Errorf("log does not say the commit was not scanned: %s", logged.String())
	}
}
