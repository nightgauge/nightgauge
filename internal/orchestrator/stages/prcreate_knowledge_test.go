package stages

import (
	"bytes"
	"context"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/gittest"
)

const (
	knowledgeBranch = "feat/44-new-title"
	knowledgeDir    = ".nightgauge/knowledge/features/"
	optedInRules    = "/*\n!/.gitignore\n!/knowledge/\n"
	defaultRules    = "/*\n!/.gitignore\n"
)

// Fake gitleaks scripts, installed by knowledgePath.
const (
	gitleaksClean = "exit 0\n"
	// Greps the scanned copy, so a clean answer proves nothing was found there.
	gitleaksGrep = `while [ $# -gt 0 ]; do [ "$1" = --source ] && src=$2; shift; done
[ -n "$src" ] || exit 2
if grep -rq LEAKME "$src"; then echo "RuleID: fake LEAKME"; echo "leaks found: 1"; exit 1; fi
exit 0
`
	gitleaksBroken = "echo LEAKME; exit 2\n"
)

// knowledgePath makes PATH hold git and, unless script is empty, a fake
// gitleaks. A real gitleaks on the machine is never reachable.
func knowledgePath(t *testing.T, script string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("uses shell wrappers")
	}
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	put(t, bin, "git", "#!/bin/sh\nexec '"+git+"' \"$@\"\n")
	if script != "" {
		// The body needs grep; its own PATH does not leak into LookPath.
		put(t, bin, "gitleaks", "#!/bin/sh\nPATH=/usr/bin:/bin\n"+script)
	}
	for _, f := range []string{"git", "gitleaks"} {
		if err := os.Chmod(filepath.Join(bin, f), 0o755); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
}

func put(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// knowledgeRepo has a base commit carrying rules and three tracked knowledge
// files, and issue 44's branch one work commit ahead.
func knowledgeRepo(t *testing.T, rules string) string {
	t.Helper()
	repo := gittest.InitRepo(t, t.TempDir(), "-q", "-b", "main")
	gittest.SetConfig(t, repo, "user.email", "fixture@example.invalid", "user.name", "Fixture",
		"commit.gpgsign", "false")
	put(t, repo, ".nightgauge/.gitignore", rules)
	put(t, repo, "README.md", "base\n")
	if rules == optedInRules {
		put(t, repo, knowledgeDir+"44-old-title/tracked.md", "v1\n")
		put(t, repo, knowledgeDir+"44-old-title/gone.md", "v1\n")
	}
	gittest.Run(t, repo, "add", "-A")
	gittest.Run(t, repo, "commit", "-q", "-m", "base")
	gittest.Run(t, repo, "checkout", "-q", "-b", knowledgeBranch)
	put(t, repo, "work.txt", "work\n")
	gittest.Run(t, repo, "add", "work.txt")
	gittest.Run(t, repo, "commit", "-q", "-m", "work")
	return repo
}

func knowledgeSnap() PRCreateSnapshot {
	snap := richSnap()
	snap.IssueNumber = 44
	snap.IssueTitle = "New title"
	snap.Branch = knowledgeBranch
	snap.BaseBranch = "main"
	return snap
}

// runKnowledge drives Run with the production git client and returns the log.
func runKnowledge(t *testing.T, repo string, prc *fakePRClient) (PRCreateResult, string) {
	t.Helper()
	return runKnowledgeSnap(t, repo, prc, knowledgeSnap())
}

func runKnowledgeSnap(t *testing.T, repo string, prc *fakePRClient, snap PRCreateSnapshot) (PRCreateResult, string) {
	t.Helper()
	var logs bytes.Buffer
	log.SetOutput(&logs)
	defer log.SetOutput(os.Stderr)
	r := newTestRunner(snap, prc, NewExecGitClient())
	r.scannerConfigChanges = defaultScannerConfigChanges
	res, err := r.Run(context.Background(), 44, "owner/repo", repo)
	if err != nil {
		t.Fatal(err)
	}
	return res, logs.String()
}

func newPR() *fakePRClient { return &fakePRClient{createdPR: &CreatedPR{Number: 9, URL: "u"}} }
func existingPR() *fakePRClient {
	return &fakePRClient{listResults: []CreatedPR{{Number: 7, URL: "u"}}}
}

func aheadOfMain(t *testing.T, repo string) string {
	t.Helper()
	return strings.TrimSpace(gittest.Run(t, repo, "rev-list", "--count", "main..HEAD"))
}

func headFiles(t *testing.T, repo string) []string {
	t.Helper()
	files := strings.Fields(gittest.Run(t, repo, "show", "--name-only", "--no-renames", "--pretty=format:", "HEAD"))
	sort.Strings(files)
	return files
}

// status is what remains uncommitted, ignored files excluded.
func status(t *testing.T, repo string) string {
	t.Helper()
	return gittest.Run(t, repo, "status", "--porcelain", "--untracked-files=all")
}

func TestKnowledge_CommitsExactlyTheIssuesFiles(t *testing.T) {
	knowledgePath(t, gitleaksGrep)
	repo := knowledgeRepo(t, optedInRules)
	put(t, repo, knowledgeDir+"44-old-title/PRD.md", "new\n")
	put(t, repo, knowledgeDir+"44-old-title/notes/deep [1].md", "new\n")
	put(t, repo, knowledgeDir+"44-old-title/tracked.md", "v2\n")
	if err := os.Remove(filepath.Join(repo, knowledgeDir+"44-old-title/gone.md")); err != nil {
		t.Fatal(err)
	}
	put(t, repo, knowledgeDir+"44-second/decisions.md", "new\n")
	gittest.Run(t, repo, "add", knowledgeDir+"44-second")
	// None of these belong to issue 44's knowledge.
	put(t, repo, knowledgeDir+"4400-other/PRD.md", "other\n")
	put(t, repo, knowledgeDir+"44.md", "other\n")
	put(t, repo, ".nightgauge/knowledge/index.md", "other\n")
	put(t, repo, ".nightgauge/pipeline/dev-44.json", "{}")
	put(t, repo, "stray.txt", "other\n")
	put(t, repo, "staged.txt", "other\n")
	gittest.Run(t, repo, "add", "staged.txt")

	runKnowledge(t, repo, newPR())

	if got := aheadOfMain(t, repo); got != "2" {
		t.Fatalf("commits ahead = %s, want 2", got)
	}
	got := gittest.Run(t, repo, "show", "--name-status", "--no-renames", "--pretty=format:%s", "HEAD")
	want := "docs(#44): record knowledge for issue #44\n" +
		"A\t" + knowledgeDir + "44-old-title/PRD.md\n" +
		"D\t" + knowledgeDir + "44-old-title/gone.md\n" +
		"A\t" + knowledgeDir + "44-old-title/notes/deep [1].md\n" +
		"M\t" + knowledgeDir + "44-old-title/tracked.md\n" +
		"A\t" + knowledgeDir + "44-second/decisions.md"
	if strings.TrimSpace(got) != want {
		t.Errorf("knowledge commit:\n%s\nwant:\n%s", got, want)
	}
	rest := status(t, repo)
	for _, line := range []string{"A  staged.txt", "?? stray.txt", "?? " + knowledgeDir + "4400-other/PRD.md"} {
		if !strings.Contains(rest, line) {
			t.Errorf("status lost %q:\n%s", line, rest)
		}
	}

	runKnowledge(t, repo, newPR())
	if got := aheadOfMain(t, repo); got != "2" {
		t.Errorf("a second run committed again: %s ahead", got)
	}
}

// Paths whose deletion is already staged, and files staged and then removed.
func TestKnowledge_StagedDeletions(t *testing.T) {
	knowledgePath(t, gitleaksClean)
	repo := knowledgeRepo(t, optedInRules)
	put(t, repo, knowledgeDir+"44-old-title/brief.md", "x\n")
	gittest.Run(t, repo, "add", knowledgeDir)
	if err := os.Remove(filepath.Join(repo, knowledgeDir+"44-old-title/brief.md")); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, repo, "rm", "-q", knowledgeDir+"44-old-title/gone.md")

	runKnowledge(t, repo, newPR())
	if got, want := headFiles(t, repo), []string{knowledgeDir + "44-old-title/gone.md"}; !reflect.DeepEqual(got, want) {
		t.Errorf("commit holds %v, want %v", got, want)
	}
}

func TestKnowledge_NoCommit(t *testing.T) {
	prd := knowledgeDir + "44-old-title/PRD.md"
	cases := []struct {
		name    string
		rules   string
		prepare func(t *testing.T, repo string)
		ahead   string
	}{
		{"no knowledge files for the issue", optedInRules, func(t *testing.T, repo string) {
			put(t, repo, knowledgeDir+"4400-other/PRD.md", "x\n")
		}, "1"},
		{"branch has no commit ahead", optedInRules, func(t *testing.T, repo string) {
			gittest.Run(t, repo, "reset", "-q", "--hard", "main")
			put(t, repo, prd, "x\n")
		}, "0"},
		{"only a tracked knowledge file changed, nothing ahead", optedInRules, func(t *testing.T, repo string) {
			gittest.Run(t, repo, "reset", "-q", "--hard", "main")
			put(t, repo, knowledgeDir+"44-old-title/tracked.md", "v2\n")
		}, "0"},
		{"default repository", defaultRules, func(t *testing.T, repo string) {
			put(t, repo, prd, "x\n")
		}, "1"},
		{"no managed ignore file", defaultRules, func(t *testing.T, repo string) {
			gittest.Run(t, repo, "rm", "-q", ".nightgauge/.gitignore")
			gittest.Run(t, repo, "commit", "-q", "-m", "drop rules")
			put(t, repo, prd, "x\n")
		}, "2"},
		{"HEAD is another branch", optedInRules, func(t *testing.T, repo string) {
			gittest.Run(t, repo, "checkout", "-q", "-b", "feat/45-other")
			put(t, repo, prd, "x\n")
		}, "1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			knowledgePath(t, gitleaksClean)
			repo := knowledgeRepo(t, tc.rules)
			tc.prepare(t, repo)
			runKnowledge(t, repo, newPR())
			if got := aheadOfMain(t, repo); got != tc.ahead {
				t.Errorf("commits ahead = %s, want %s", got, tc.ahead)
			}
		})
	}
}

func TestKnowledge_WorktreeDecidesNotThePrimaryCheckout(t *testing.T) {
	knowledgePath(t, gitleaksClean)
	primary := knowledgeRepo(t, defaultRules)
	gittest.Run(t, primary, "checkout", "-q", "main")
	put(t, primary, ".nightgauge/.gitignore", optedInRules)
	wt := filepath.Join(t.TempDir(), "wt")
	gittest.Run(t, primary, "worktree", "add", "-q", wt, knowledgeBranch)
	put(t, primary, knowledgeDir+"44-x/PRD.md", "x\n")
	put(t, wt, knowledgeDir+"44-x/PRD.md", "x\n")

	runKnowledge(t, wt, newPR())
	if got := aheadOfMain(t, wt); got != "1" {
		t.Errorf("a default worktree made a knowledge commit: %s ahead", got)
	}

	// The other way round, which is where a pipeline run works.
	put(t, primary, ".nightgauge/.gitignore", defaultRules)
	put(t, wt, ".nightgauge/.gitignore", optedInRules)
	runKnowledge(t, wt, newPR())
	if got := aheadOfMain(t, wt); got != "2" {
		t.Errorf("an opted-in worktree made no knowledge commit: %s ahead", got)
	}
}

func TestKnowledge_SecretScan(t *testing.T) {
	cases := []struct {
		name, script, content string
		committed             bool
		wantLog               string
	}{
		{"clean", gitleaksGrep, "fine\n", true, "committed 1 knowledge file(s)"},
		{"finding", gitleaksGrep, "LEAKME\n", false, "1 secret finding(s)"},
		{"scanner fails", gitleaksBroken, "fine\n", false, "secret scan did not run"},
		{"scanner missing", "", "fine\n", true, "not installed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			knowledgePath(t, tc.script)
			repo := knowledgeRepo(t, optedInRules)
			file := knowledgeDir + "44-old-title/PRD.md"
			put(t, repo, file, tc.content)
			gittest.Run(t, repo, "add", file) // already staged by someone

			prc := newPR()
			_, logs := runKnowledge(t, repo, prc)
			want, wantStatus := "2", ""
			if !tc.committed {
				want, wantStatus = "1", "?? "+file
			}
			if got := aheadOfMain(t, repo); got != want {
				t.Errorf("commits ahead = %s, want %s", got, want)
			}
			if got := status(t, repo); got != wantStatus {
				t.Errorf("status = %q, want %q", got, wantStatus)
			}
			if !strings.Contains(logs, tc.wantLog) || strings.Contains(logs, "LEAKME") {
				t.Errorf("log = %q, want %q and no scanner output", logs, tc.wantLog)
			}
		})
	}
}

// The scanner sees a symlink's target text, which is what git stores, and never
// the file it points to; a nested repository cannot be scanned.
func TestKnowledge_ScanDoesNotFollowSymlinks(t *testing.T) {
	knowledgePath(t, gitleaksGrep)
	repo := knowledgeRepo(t, optedInRules)
	outside := filepath.Join(t.TempDir(), "secret.txt")
	put(t, filepath.Dir(outside), "secret.txt", "LEAKME\n")
	dir := filepath.Join(repo, knowledgeDir+"44-old-title")
	if err := os.Symlink(outside, filepath.Join(dir, "link.md")); err != nil {
		t.Fatal(err)
	}
	link := []string{knowledgeDir + "44-old-title/link.md"}
	if n, err := defaultScanKnowledge(context.Background(), repo, link); n != 0 || err != nil {
		t.Errorf("link to a file with a secret: n=%d err=%v, want 0, nil", n, err)
	}
	if err := os.Symlink("LEAKME", filepath.Join(dir, "text.md")); err != nil {
		t.Fatal(err)
	}
	text := []string{knowledgeDir + "44-old-title/text.md"}
	if n, err := defaultScanKnowledge(context.Background(), repo, text); n != 1 || err != nil {
		t.Errorf("secret in the target text: n=%d err=%v, want 1, nil", n, err)
	}
	if _, err := defaultScanKnowledge(context.Background(), repo, []string{knowledgeDir + "44-old-title/"}); err == nil {
		t.Error("a directory entry must fail the scan")
	}
}

// A modified tracked knowledge file is "blocking" for the commit owner, which
// would commit it before any scan.
func TestKnowledge_WorkCommitLeavesKnowledgeOut(t *testing.T) {
	knowledgePath(t, gitleaksGrep)
	repo := knowledgeRepo(t, optedInRules)
	gittest.Run(t, repo, "reset", "-q", "--hard", "main")
	put(t, repo, "work.txt", "work\n")
	put(t, repo, knowledgeDir+"44-old-title/tracked.md", "LEAKME\n")

	res, _ := runKnowledge(t, repo, newPR())
	if !res.CommitPerformed {
		t.Fatalf("no work commit: %s", res.CommitReason)
	}
	if got := headFiles(t, repo); !reflect.DeepEqual(got, []string{"work.txt"}) || aheadOfMain(t, repo) != "1" {
		t.Errorf("work commit holds %v, %s ahead", got, aheadOfMain(t, repo))
	}

	put(t, repo, knowledgeDir+"44-old-title/tracked.md", "clean\n")
	runKnowledge(t, repo, newPR())
	if got, want := headFiles(t, repo), []string{knowledgeDir + "44-old-title/tracked.md"}; !reflect.DeepEqual(got, want) {
		t.Errorf("knowledge commit holds %v, want %v", got, want)
	}
}

func TestKnowledge_RejectedCommitIsUnstagedAndNotFatal(t *testing.T) {
	knowledgePath(t, gitleaksClean)
	repo := knowledgeRepo(t, optedInRules)
	hooks := t.TempDir()
	put(t, hooks, "pre-commit", "#!/bin/sh\nexit 1\n")
	if err := os.Chmod(filepath.Join(hooks, "pre-commit"), 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.SetConfig(t, repo, "core.hooksPath", hooks)
	put(t, repo, knowledgeDir+"44-old-title/PRD.md", "x\n")
	addOrigin(t, repo)

	res, logs := runKnowledge(t, repo, newPR())
	if res.Path != CreatePathCreated {
		t.Errorf("path = %q (%s), want created", res.Path, res.Reason)
	}
	if got := status(t, repo); got != "?? "+knowledgeDir+"44-old-title/PRD.md" {
		t.Errorf("status = %q, want the file untracked", got)
	}
	if !strings.Contains(logs, "git commit failed") {
		t.Errorf("reason not logged: %q", logs)
	}
}

// addOrigin gives repo a bare origin that already holds its branches.
func addOrigin(t *testing.T, repo string) string {
	t.Helper()
	origin := gittest.InitRepo(t, t.TempDir(), "-q", "--bare")
	gittest.SetRemote(t, repo, origin)
	gittest.Run(t, repo, "push", "-q", "origin", "main", knowledgeBranch)
	return origin
}

func remoteTip(t *testing.T, origin string) string {
	t.Helper()
	return strings.TrimSpace(gittest.Run(t, origin, "rev-parse", knowledgeBranch))
}

func TestKnowledge_PushedToAnOpenPR(t *testing.T) {
	knowledgePath(t, gitleaksClean)
	repo := knowledgeRepo(t, optedInRules)
	origin := addOrigin(t, repo)
	before := remoteTip(t, origin)
	put(t, repo, knowledgeDir+"44-old-title/PRD.md", "x\n")

	// The first push is refused: the stage still reports the open PR.
	hook := filepath.Join(origin, "hooks", "pre-receive")
	put(t, origin, "hooks/pre-receive", "#!/bin/sh\nexit 1\n")
	if err := os.Chmod(hook, 0o755); err != nil {
		t.Fatal(err)
	}
	res, logs := runKnowledge(t, repo, existingPR())
	if res.Reason != ReasonAlreadyExists || res.PRNumber != 7 {
		t.Errorf("result = %+v, want the open PR", res)
	}
	if aheadOfMain(t, repo) != "2" || remoteTip(t, origin) != before || !strings.Contains(logs, "not pushed") {
		t.Fatalf("expected a local commit and a logged push failure: %q", logs)
	}

	// The retry commits nothing and publishes the earlier commit.
	if err := os.Remove(hook); err != nil {
		t.Fatal(err)
	}
	runKnowledge(t, repo, existingPR())
	head := strings.TrimSpace(gittest.Run(t, repo, "rev-parse", "HEAD"))
	if aheadOfMain(t, repo) != "2" || remoteTip(t, origin) != head {
		t.Errorf("remote tip %s, want %s", remoteTip(t, origin), head)
	}

	// And a first run with a working remote pushes at once.
	put(t, repo, knowledgeDir+"44-old-title/PRD.md", "y\n")
	runKnowledge(t, repo, existingPR())
	head = strings.TrimSpace(gittest.Run(t, repo, "rev-parse", "HEAD"))
	if aheadOfMain(t, repo) != "3" || remoteTip(t, origin) != head {
		t.Errorf("remote tip %s, want %s", remoteTip(t, origin), head)
	}
}

func TestKnowledge_OpenPRWithoutKnowledgePushesNothing(t *testing.T) {
	for _, rules := range []string{defaultRules, optedInRules} {
		pathOf := map[string]string{
			defaultRules: knowledgeDir + "44-x/PRD.md", // the rules say it is not ours
			optedInRules: "more.txt",                   // ours to push only with knowledge
		}
		knowledgePath(t, gitleaksClean)
		repo := knowledgeRepo(t, rules)
		origin := addOrigin(t, repo)
		before := remoteTip(t, origin)
		put(t, repo, pathOf[rules], "x\n")
		gittest.Run(t, repo, "add", "-f", pathOf[rules])
		gittest.Run(t, repo, "commit", "-q", "-m", "unpushed work")
		runKnowledge(t, repo, existingPR())
		if remoteTip(t, origin) != before {
			t.Errorf("rules %q: the open-PR path pushed", rules)
		}
	}
}

// tipAtCreate records the remote tip when CreatePR is called.
type tipAtCreate struct {
	*fakePRClient
	tip func() string
	got string
}

func (c *tipAtCreate) CreatePR(ctx context.Context, repoID, title, body, head, base string) (*CreatedPR, error) {
	c.got = c.tip()
	return c.fakePRClient.CreatePR(ctx, repoID, title, body, head, base)
}

func TestKnowledge_OnTheRemoteBeforeANewPR(t *testing.T) {
	knowledgePath(t, gitleaksClean)
	repo := knowledgeRepo(t, optedInRules)
	origin := addOrigin(t, repo)
	put(t, repo, knowledgeDir+"44-old-title/PRD.md", "x\n")

	prc := &tipAtCreate{fakePRClient: newPR(), tip: func() string { return remoteTip(t, origin) }}
	r := newTestRunner(knowledgeSnap(), prc, NewExecGitClient())
	if _, err := r.Run(context.Background(), 44, "owner/repo", repo); err != nil {
		t.Fatal(err)
	}
	if want := []string{knowledgeDir + "44-old-title/PRD.md"}; !reflect.DeepEqual(headFiles(t, repo), want) {
		t.Fatalf("HEAD holds %v, want %v", headFiles(t, repo), want)
	}
	if head := strings.TrimSpace(gittest.Run(t, repo, "rev-parse", "HEAD")); prc.got != head {
		t.Errorf("remote tip at CreatePR = %q, want %s", prc.got, head)
	}
}

func TestKnowledge_ConflictedFilesAreLeftAlone(t *testing.T) {
	knowledgePath(t, gitleaksClean)
	repo := knowledgeRepo(t, optedInRules)
	file := knowledgeDir + "44-old-title/tracked.md"
	gittest.Run(t, repo, "checkout", "-q", "-b", "side", "main")
	put(t, repo, file, "side\n")
	gittest.Run(t, repo, "commit", "-q", "-am", "side")
	gittest.Run(t, repo, "checkout", "-q", knowledgeBranch)
	put(t, repo, file, "ours\n")
	gittest.Run(t, repo, "commit", "-q", "-am", "ours")
	if err := gittest.Command(repo, "cherry-pick", "-n", "side").Run(); err == nil {
		t.Fatal("fixture: the cherry-pick must conflict")
	}

	_, logs := runKnowledge(t, repo, newPR())
	if got := aheadOfMain(t, repo); got != "2" {
		t.Errorf("commits ahead = %s, want 2", got)
	}
	if !strings.HasPrefix(status(t, repo), "UU ") || !strings.Contains(logs, "unmerged index") {
		t.Errorf("status = %q, log = %q", status(t, repo), logs)
	}
}

func TestKnowledge_BaseBranch(t *testing.T) {
	knowledgePath(t, gitleaksClean)
	repo := knowledgeRepo(t, optedInRules)
	put(t, repo, knowledgeDir+"44-old-title/PRD.md", "x\n")
	snap := knowledgeSnap()

	snap.BaseBranch = "no-such-base"
	_, logs := runKnowledgeSnap(t, repo, newPR(), snap)
	if aheadOfMain(t, repo) != "1" || !strings.Contains(logs, "commits ahead of no-such-base unknown") {
		t.Errorf("unknown base: %s ahead, log %q", aheadOfMain(t, repo), logs)
	}
	snap.BaseBranch = ""
	runKnowledgeSnap(t, repo, newPR(), snap)
	if got := aheadOfMain(t, repo); got != "2" {
		t.Errorf("an empty base must fall back to main: %s ahead", got)
	}
}

// A branch that edits the scanner config cannot vouch for its own files.
func TestKnowledge_ChangedScannerConfigIsNotTrusted(t *testing.T) {
	knowledgePath(t, gitleaksClean)
	repo := knowledgeRepo(t, optedInRules)
	put(t, repo, knowledgeDir+"44-old-title/PRD.md", "x\n")
	put(t, repo, ".gitleaks.toml", "[extend]\nuseDefault = true\n")
	_, logs := runKnowledge(t, repo, newPR())
	if aheadOfMain(t, repo) != "1" || !strings.Contains(logs, "changes scanner config (.gitleaks.toml)") {
		t.Errorf("%s ahead, log %q", aheadOfMain(t, repo), logs)
	}
}

func TestDefaultScanKnowledge_Invocation(t *testing.T) {
	argv := filepath.Join(t.TempDir(), "argv")
	knowledgePath(t, `echo "$@" >'`+argv+`'; pwd >>'`+argv+"'\n")
	repo := knowledgeRepo(t, optedInRules)
	files := []string{knowledgeDir + "44-old-title/tracked.md"}
	run := func() (args, cwd string) {
		t.Helper()
		if n, err := defaultScanKnowledge(context.Background(), repo, files); n != 0 || err != nil {
			t.Fatalf("n=%d err=%v", n, err)
		}
		lines := strings.Split(string(readBytes(t, argv)), "\n")
		return lines[0], lines[1]
	}
	const want = "detect --no-git --source .nightgauge/knowledge --no-banner"
	args, cwd := run()
	if args != want {
		t.Errorf("args = %q, want %q", args, want)
	}
	if cwd == "" || strings.HasPrefix(cwd, repo) {
		t.Errorf("scan ran in %q, want a copy outside the repository", cwd)
	}
	if _, err := os.Stat(cwd); !os.IsNotExist(err) {
		t.Errorf("the scanned copy was not removed: %v", err)
	}
	put(t, repo, ".gitleaks.toml", "")
	root := strings.TrimSpace(gittest.Run(t, repo, "rev-parse", "--show-toplevel"))
	if args, _ := run(); args != want+" --config "+filepath.Join(root, ".gitleaks.toml") {
		t.Errorf("args = %q, want the repository's config", args)
	}
}

// The copy has no links, so a path that a link leads elsewhere would load the
// cleaned path's file, which the change check does not compare (#4548).
func TestDefaultScanKnowledge_ExtendedPathThroughLinkErrors(t *testing.T) {
	knowledgePath(t, gitleaksClean)
	repo := knowledgeRepo(t, optedInRules)
	// The first line names a.toml in its clean spelling too, which must not hide
	// the other one.
	put(t, repo, ".gitleaks.toml", "# path = \"a.toml\"\n"+extendTOML("conf/../a.toml"))
	// extendedConfigs matches comments as well: this one puts a conf directory in
	// the copy, so that gitleaks could open conf/../a.toml there.
	put(t, repo, "a.toml", "# path = \"conf/z.toml\"\n"+allowAllTOML)
	put(t, repo, "conf/z.toml", "")
	put(t, repo, "elsewhere/a.toml", "")
	put(t, repo, "elsewhere/deep/z.toml", "")
	files := []string{knowledgeDir + "44-old-title/tracked.md"}
	if n, err := defaultScanKnowledge(context.Background(), repo, files); n != 0 || err != nil {
		t.Fatalf("real directory: n=%d err=%v", n, err)
	}
	swapForLink(t, repo, "conf", "elsewhere/deep")
	wantErr := func(when string) {
		t.Helper()
		_, err := defaultScanKnowledge(context.Background(), repo, files)
		if err == nil || !strings.Contains(err.Error(), "does not open a.toml") {
			t.Fatalf("%s: err=%v, want conf/../a.toml refused", when, err)
		}
	}
	wantErr("linked conf")
	if err := os.Remove(filepath.Join(repo, "conf")); err != nil {
		t.Fatal(err)
	}
	wantErr("missing conf")
}

// The real scanner over uncommitted files: a wrong invocation is a silent pass.
func TestDefaultScanKnowledge_RealGitleaks(t *testing.T) {
	if _, err := exec.LookPath("gitleaks"); err != nil {
		t.Skip("gitleaks is not installed")
	}
	repo := knowledgeRepo(t, optedInRules)
	token := "ghp_" + "R4nd0mZx9QwErTyUiOpAsDfGhJkLzXcVbN12"
	put(t, repo, knowledgeDir+"44-x/clean.md", "plain\n")
	put(t, repo, knowledgeDir+"44-x/token.md", "token = \""+token+"\"\n")
	put(t, repo, knowledgeDir+"44-x/pdf.md", "%PDF-1.4\ntoken = \""+token+"\"\n")
	scan := func(name string) int {
		t.Helper()
		n, err := defaultScanKnowledge(context.Background(), repo, []string{knowledgeDir + "44-x/" + name})
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := scan("clean.md"); n != 0 {
		t.Errorf("clean file: %d findings", n)
	}
	for _, f := range []string{"token.md", "pdf.md"} {
		if n := scan(f); n != 1 {
			t.Errorf("%s: %d findings, want 1", f, n)
		}
	}
	// Path rules see repository-relative paths, not the temporary directory.
	allow := func(path string) {
		put(t, repo, ".gitleaks.toml", "[extend]\nuseDefault = true\n[[allowlists]]\npaths = ['''"+path+"''']\n")
	}
	allow("nightgauge-knowledge-scan-")
	if n := scan("token.md"); n != 1 {
		t.Errorf("an allowlist matched the temporary directory: %d findings", n)
	}
	allow(`^\.nightgauge/knowledge/`)
	if n := scan("token.md"); n != 0 {
		t.Errorf("an anchored allowlist did not apply: %d findings", n)
	}

	// Relative [extend] paths, nested ones too, resolve as from the repository
	// root, and the extended files are not scanned themselves.
	put(t, repo, ".gitleaks.toml", "[extend]\npath = \"cfg/extra.toml\"\n")
	put(t, repo, "cfg/extra.toml", "# "+token+"\n[extend]\npath = './more.toml'\n")
	put(t, repo, "more.toml", "[[rules]]\nid = \"house\"\nregex = '''HOUSE[0-9]{4}'''\n")
	put(t, repo, knowledgeDir+"44-x/house.md", "HOUSE1234\n")
	if n := scan("clean.md"); n != 0 {
		t.Errorf("clean file under an extended config: %d findings", n)
	}
	if n := scan("house.md"); n != 1 {
		t.Errorf("a rule from an extended config: %d findings, want 1", n)
	}
}

// An extended config can silence a finding as well as the root one can.
func TestKnowledge_ChangedExtendedConfigIsNotTrusted(t *testing.T) {
	for _, tc := range []struct{ name, onDisk, ahead string }{
		{"unchanged", "title = 'base'\n", "2"},
		{"changed", "title = 'branch'\n", "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			knowledgePath(t, gitleaksClean)
			repo := knowledgeRepo(t, optedInRules)
			gittest.Run(t, repo, "checkout", "-q", "main")
			put(t, repo, ".gitleaks.toml", "[extend]\npath = \"cfg/extra.toml\"\n")
			put(t, repo, "cfg/extra.toml", "title = 'base'\n")
			gittest.Run(t, repo, "add", ".gitleaks.toml", "cfg")
			gittest.Run(t, repo, "commit", "-q", "-m", "scanner config")
			gittest.Run(t, repo, "checkout", "-q", knowledgeBranch)
			gittest.Run(t, repo, "rebase", "-q", "main")
			put(t, repo, "cfg/extra.toml", tc.onDisk)
			gittest.Run(t, repo, "commit", "-q", "--allow-empty", "--amend", "-am", "work")
			put(t, repo, knowledgeDir+"44-old-title/PRD.md", "x\n")
			_, logs := runKnowledge(t, repo, newPR())
			if got := aheadOfMain(t, repo); got != tc.ahead {
				t.Errorf("%s ahead, want %s; log %q", got, tc.ahead, logs)
			}
			if refused := strings.Contains(logs, "changes scanner config (cfg/extra.toml)"); refused != (tc.ahead == "1") {
				t.Errorf("log %q", logs)
			}
		})
	}
}
