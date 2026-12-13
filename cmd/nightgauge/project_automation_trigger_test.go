package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/gittest"
	"github.com/nightgauge/nightgauge/pkg/types"
)

func writeScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("#!/usr/bin/env bash\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRunAutomationTriggerSkippedWithoutScript(t *testing.T) {
	var stderr bytes.Buffer
	if got := runAutomationTrigger(context.Background(), &stderr, nil, 7, "in-review", ""); got != automationSkipped {
		t.Fatalf("result = %q, want %q", got, automationSkipped)
	}
	if stderr.Len() != 0 {
		t.Fatalf("stderr = %q, want empty", stderr.String())
	}
}

func TestRunAutomationTriggerPassesArgs(t *testing.T) {
	dir := t.TempDir()
	argv := filepath.Join(dir, "argv")
	script := writeScript(t, dir, "trigger.sh", `printf '%s|' "$@" > "`+argv+`"; echo ran`+"\n")
	var stderr bytes.Buffer
	if got := runAutomationTrigger(context.Background(), &stderr, &automationTrigger{Script: script}, 42, "in-review", "in-progress"); got != automationOK {
		t.Fatalf("result = %q, want ok; stderr=%s", got, stderr.String())
	}
	data, err := os.ReadFile(argv)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "42|in-review|in-progress|" {
		t.Fatalf("argv = %q", data)
	}
	if !strings.Contains(stderr.String(), "ran") {
		t.Fatalf("script stdout not routed to stderr: %q", stderr.String())
	}
}

func TestRunAutomationTriggerFailureIsWarning(t *testing.T) {
	script := writeScript(t, t.TempDir(), "trigger.sh", "exit 1\n")
	var stderr bytes.Buffer
	if got := runAutomationTrigger(context.Background(), &stderr, &automationTrigger{Script: script}, 9, "done", ""); got != automationFailed {
		t.Fatalf("result = %q, want failed", got)
	}
	msg := stderr.String()
	if !strings.Contains(msg, "#9") || !strings.Contains(msg, "status change kept") {
		t.Fatalf("warning = %q", msg)
	}
}

type nilItemReader struct{}

func (nilItemReader) GetItemWithoutRelations(context.Context, string, string, int) (*types.BoardItem, error) {
	return nil, nil
}

func TestPreviousStatusToken(t *testing.T) {
	ctx := context.Background()
	var stderr bytes.Buffer
	if got := previousStatusToken(ctx, &stderr, fakeItemReader{status: "In progress"}, "o", "r", 1); got != "in-progress" {
		t.Fatalf("got %q, want in-progress", got)
	}
	if stderr.Len() != 0 {
		t.Fatalf("a successful read warned: %q", stderr.String())
	}
	if got := previousStatusToken(ctx, &stderr, fakeItemReader{err: errors.New("boom")}, "o", "r", 31); got != "" {
		t.Fatalf("got %q, want empty on read error", got)
	}
	if msg := stderr.String(); !strings.Contains(msg, "#31") || !strings.Contains(msg, "boom") {
		t.Fatalf("read error warning = %q, want the issue and the cause", msg)
	}
	stderr.Reset()
	if got := previousStatusToken(ctx, &stderr, nilItemReader{}, "o", "r", 1); got != "" {
		t.Fatalf("got %q, want empty for an issue not on the board", got)
	}
	if stderr.Len() != 0 {
		t.Fatalf("an issue not on the board warned: %q", stderr.String())
	}
}

// TestAutomationTriggerRealScripts runs the repository's own trigger and
// dispatch scripts in dry-run mode: a matching status writes an audit entry,
// a non-matching status succeeds and writes nothing.
func TestAutomationTriggerRealScripts(t *testing.T) {
	for _, bin := range []string{"bash", "yq", "jq"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not on PATH", bin)
		}
	}
	src, err := filepath.Abs(filepath.Join("..", "..", "scripts"))
	if err != nil {
		t.Fatal(err)
	}
	repo := t.TempDir()
	// The scripts live outside the repository, as the default-branch copy
	// sync-status materializes does (#3966).
	scripts := filepath.Join(t.TempDir(), "scripts")
	if err := os.MkdirAll(filepath.Join(scripts, "handlers"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"automation-trigger.sh", "automation-dispatch.sh"} {
		copyExecutable(t, filepath.Join(src, name), filepath.Join(scripts, name))
	}
	handlers, _ := filepath.Glob(filepath.Join(src, "handlers", "*.sh"))
	for _, h := range handlers {
		copyExecutable(t, h, filepath.Join(scripts, "handlers", filepath.Base(h)))
	}
	if err := os.MkdirAll(filepath.Join(repo, ".nightgauge"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := `automations:
  dry_run: true
  triggers:
    - name: "label-on-review"
      trigger: "in-review"
      actions:
        - type: "add_label"
          label: "reviewing"
`
	if err := os.WriteFile(filepath.Join(repo, ".nightgauge", "config.yaml"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}

	// PATH: the real yq/jq/bash through symlinks, and no gh and no
	// nightgauge: the binary is reached only through NIGHTGAUGE_BIN (#3966).
	bin := t.TempDir()
	logFile := filepath.Join(t.TempDir(), "automation.log")
	stub := writeScript(t, t.TempDir(), "nightgauge-stub", "echo '"+logFile+"'\n")
	oldBin := automationTriggerBinary
	automationTriggerBinary = func() (string, error) { return stub, nil }
	t.Cleanup(func() { automationTriggerBinary = oldBin })
	for _, tool := range []string{"bash", "yq", "jq", "date", "dirname", "mkdir", "cat", "env", "basename", "sed", "tr", "head", "awk", "printf"} {
		if p, lookErr := exec.LookPath(tool); lookErr == nil {
			_ = os.Symlink(p, filepath.Join(bin, tool))
		}
	}
	t.Setenv("PATH", bin)

	trigger := &automationTrigger{Script: filepath.Join(scripts, "automation-trigger.sh"), RepoRoot: repo}
	var stderr bytes.Buffer
	if got := runAutomationTrigger(context.Background(), &stderr, trigger, 12, "in-review", "in-progress"); got != automationOK {
		t.Fatalf("matching status: result = %q; output:\n%s", got, stderr.String())
	}
	data, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("no audit log written: %v; output:\n%s", err, stderr.String())
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 1 || !strings.Contains(lines[0], `"label-on-review"`) {
		t.Fatalf("audit log = %q", data)
	}

	stderr.Reset()
	if got := runAutomationTrigger(context.Background(), &stderr, trigger, 12, "done", "in-review"); got != automationOK {
		t.Fatalf("non-matching status: result = %q; output:\n%s", got, stderr.String())
	}
	after, _ := os.ReadFile(logFile)
	if string(after) != string(data) {
		t.Fatalf("non-matching status wrote to the audit log: %q", after)
	}
}

func copyExecutable(t *testing.T, from, to string) {
	t.Helper()
	data, err := os.ReadFile(from)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(to, data, 0o755); err != nil {
		t.Fatal(err)
	}
}

// initDefaultBranchRepo makes a repository whose origin is o/r and whose
// origin/main carries the given files. When files carry the trigger but no
// .nightgauge/config.yaml, an empty automations config is added: without one
// the default branch has no automations (#3965).
func initDefaultBranchRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	if _, ok := files[automationTriggerRelPath]; ok {
		if _, ok := files[automationConfigRelPath]; !ok {
			files[automationConfigRelPath] = "automations: {}\n"
		}
	}
	repo := t.TempDir()
	gittest.InitRepo(t, repo, "-q", "-b", "main")
	gittest.Run(t, repo, "remote", "add", "origin", "git@github.com:o/r.git")
	for rel, body := range files {
		dst := filepath.Join(repo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	gittest.Run(t, repo, "add", "-A")
	gittest.Run(t, repo, "commit", "-q", "--allow-empty", "-m", "init")
	gittest.Run(t, repo, "update-ref", "refs/remotes/origin/main", "HEAD")
	gittest.Run(t, repo, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
	return repo
}

func TestAutomationTriggerScriptResolution(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	ctx := context.Background()

	// A default branch without the trigger has no automations, even when the
	// working tree has one.
	empty := initDefaultBranchRepo(t, nil)
	t.Chdir(empty)
	writeScript(t, mustMkdir(t, filepath.Join(empty, "scripts")), "automation-trigger.sh", "exit 0\n")
	var warn bytes.Buffer
	if got := automationTriggerScript(ctx, &warn, "o", "r"); got != nil {
		t.Fatalf("script only in the working tree: got %+v, want skip", got)
	}
	if warn.Len() != 0 {
		t.Fatalf("no automations warned: %q", warn.String())
	}

	repo := initDefaultBranchRepo(t, map[string]string{
		"scripts/automation-trigger.sh":  "#!/usr/bin/env bash\necho trigger\n",
		"scripts/automation-dispatch.sh": "#!/usr/bin/env bash\n",
		"scripts/handlers/add-label.sh":  "#!/usr/bin/env bash\necho add\n",
		"scripts/handlers/run-script.sh": "#!/usr/bin/env bash\n",
	})
	t.Chdir(repo)
	got := automationTriggerScript(ctx, io.Discard, "O", "R")
	if got == nil {
		t.Fatal("matching target: got skip")
	}
	if mustEval(t, got.RepoRoot) != mustEval(t, repo) {
		t.Fatalf("RepoRoot = %q, want %q", got.RepoRoot, repo)
	}
	if strings.HasPrefix(mustEval(t, got.Script), mustEval(t, repo)) {
		t.Fatalf("script %q runs from the checkout", got.Script)
	}
	scriptsDir := filepath.Dir(got.Script)
	for _, rel := range []string{"automation-dispatch.sh", "handlers/add-label.sh", "handlers/run-script.sh"} {
		info, err := os.Stat(filepath.Join(scriptsDir, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("%s not materialized: %v", rel, err)
		}
		if info.Mode().Perm()&0o100 == 0 {
			t.Fatalf("%s not executable: %v", rel, info.Mode())
		}
	}
	got.Close()
	if _, err := os.Stat(got.Script); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Close left the scripts behind (stat err %v)", err)
	}

	// Another target repository is skipped silently: it is not an error.
	warn.Reset()
	if got := automationTriggerScript(ctx, &warn, "o", "other"); got != nil {
		t.Fatalf("other target repository: got %+v, want skip", got)
	}
	if warn.Len() != 0 {
		t.Fatalf("other target repository warned: %q", warn.String())
	}

	// Fail closed: a local-path or file:// origin (which a naive parser reads
	// as "o/r"), or none at all, skips the script with a warning that does not
	// echo the remote URL.
	for _, url := range []string{"/local/path", "file:///o/r", "https://user:s3cret@example.com/x"} {
		gittest.Run(t, repo, "remote", "set-url", "origin", url)
		warn.Reset()
		if got := automationTriggerScript(ctx, &warn, "o", "r"); got != nil {
			t.Fatalf("origin %q: got %+v, want skip", url, got)
		}
		if !strings.Contains(warn.String(), "not an owner/repo forge remote") {
			t.Fatalf("origin %q: no warning, stderr %q", url, warn.String())
		}
		if strings.Contains(warn.String(), "s3cret") {
			t.Fatalf("origin %q: warning leaks the remote URL: %q", url, warn.String())
		}
	}
	gittest.Run(t, repo, "remote", "remove", "origin")
	warn.Reset()
	if got := automationTriggerScript(ctx, &warn, "o", "r"); got != nil {
		t.Fatalf("no origin: got %+v, want skip", got)
	}
	if !strings.Contains(warn.String(), "missing or not an owner/repo forge remote") {
		t.Fatalf("no origin: no warning, stderr %q", warn.String())
	}

	// Fail closed: without origin/<default> nothing runs, not the working
	// tree's script nor a local branch's.
	gittest.Run(t, repo, "remote", "add", "origin", "git@github.com:o/r.git")
	gittest.Run(t, repo, "update-ref", "-d", "refs/remotes/origin/main")
	warn.Reset()
	if got := automationTriggerScript(ctx, &warn, "o", "r"); got != nil {
		t.Fatalf("missing origin/main: got %+v, want skip", got)
	}
	if !strings.Contains(warn.String(), "origin/main is not available") {
		t.Fatalf("missing origin/main: no warning, stderr %q", warn.String())
	}

	// Outside any git repository there is nothing to run.
	t.Chdir(t.TempDir())
	if got := automationTriggerScript(ctx, io.Discard, "o", "r"); got != nil {
		t.Fatalf("outside a repository: got %+v, want skip", got)
	}
}

// TestAutomationTriggerIgnoresFeatureBranchScript proves a branch cannot
// change what runs (#3966): a committed and an uncommitted edit to the
// trigger on a feature branch are ignored in favour of origin/main's.
func TestAutomationTriggerIgnoresFeatureBranchScript(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	marker := filepath.Join(t.TempDir(), "marker")
	body := func(who string) string {
		return "#!/usr/bin/env bash\nprintf " + who + " > '" + marker + "'\n"
	}
	repo := initDefaultBranchRepo(t, map[string]string{"scripts/automation-trigger.sh": body("main")})
	gittest.Run(t, repo, "checkout", "-q", "-b", "feature")
	triggerPath := filepath.Join(repo, "scripts", "automation-trigger.sh")
	if err := os.WriteFile(triggerPath, []byte(body("feature")), 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, repo, "commit", "-q", "-am", "feature trigger")
	if err := os.WriteFile(triggerPath, []byte(body("uncommitted")), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(repo)

	trigger := automationTriggerScript(context.Background(), io.Discard, "o", "r")
	if trigger == nil {
		t.Fatal("got skip")
	}
	defer trigger.Close()
	var stderr bytes.Buffer
	if got := runAutomationTrigger(context.Background(), &stderr, trigger, 5, "in-review", "in-progress"); got != automationOK {
		t.Fatalf("result = %q; output:\n%s", got, stderr.String())
	}
	data, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "main" {
		t.Fatalf("ran the %q trigger, want main's", data)
	}
}

// TestAutomationTriggerMaterializer covers the listing and read (#3966):
// NUL-separated paths, presence from the listing, git's stderr in warnings,
// and non-regular entries refused.
func TestAutomationTriggerMaterializer(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	ctx := context.Background()
	trigger := "#!/usr/bin/env bash\necho trigger\n"
	resolve := func(t *testing.T, repo string) (*automationTrigger, string) {
		t.Helper()
		t.Chdir(repo)
		var warn bytes.Buffer
		got := automationTriggerScript(ctx, &warn, "o", "r")
		t.Cleanup(got.Close)
		return got, warn.String()
	}

	t.Run("odd paths and bodies round-trip", func(t *testing.T) {
		odd := "scripts/handlers/odd name\nline.sh"
		files := map[string]string{
			automationTriggerRelPath: trigger,
			odd:                      "no trailing newline",
			"scripts/handlers/b.sh":  "\x00\x01binary\n\n",
		}
		got, warn := resolve(t, initDefaultBranchRepo(t, files))
		if got == nil {
			t.Fatalf("got skip; stderr %q", warn)
		}
		root := filepath.Dir(filepath.Dir(got.Script))
		for rel, want := range files {
			data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
			if err != nil || string(data) != want {
				t.Errorf("%q = %q (err %v), want %q", rel, data, err, want)
			}
		}
	})

	t.Run("missing dispatcher still yields the trigger", func(t *testing.T) {
		got, warn := resolve(t, initDefaultBranchRepo(t, map[string]string{automationTriggerRelPath: trigger}))
		if got == nil || warn != "" {
			t.Fatalf("got %+v, stderr %q; want the trigger, no warning", got, warn)
		}
	})

	t.Run("git failure warns with git's reason", func(t *testing.T) {
		repo := initDefaultBranchRepo(t, map[string]string{
			automationTriggerRelPath:        trigger,
			"scripts/handlers/add-label.sh": "#!/usr/bin/env bash\n",
		})
		removeObject(t, repo, "refs/remotes/origin/main:scripts")
		got, warn := resolve(t, repo)
		if got != nil {
			t.Fatalf("unreadable tree: got %+v, want skip", got)
		}
		// The code's own prefix, then the exit status, then git's stderr.
		_, reason, ok := strings.Cut(warn, "list scripts on origin/main: git ls-tree: exit status ")
		if _, gitText, _ := strings.Cut(reason, ": "); !ok || strings.TrimSpace(gitText) == "" {
			t.Fatalf("warning lacks git's reason: %q", warn)
		}
	})

	t.Run("blob missing from the object store fails closed", func(t *testing.T) {
		repo := initDefaultBranchRepo(t, map[string]string{
			automationTriggerRelPath:        trigger,
			"scripts/handlers/add-label.sh": "#!/usr/bin/env bash\necho unique\n",
		})
		removeObject(t, repo, "refs/remotes/origin/main:scripts/handlers/add-label.sh")
		got, warn := resolve(t, repo)
		if got != nil {
			t.Fatalf("got %+v, want skip", got)
		}
		if !strings.Contains(warn, "scripts/handlers/add-label.sh") || !strings.Contains(warn, "missing") {
			t.Fatalf("warning %q", warn)
		}
	})

	t.Run("symlinked handler is refused", func(t *testing.T) {
		repo := initDefaultBranchRepo(t, map[string]string{automationTriggerRelPath: trigger})
		mustMkdir(t, filepath.Join(repo, "scripts", "handlers"))
		if err := os.Symlink("../automation-trigger.sh",
			filepath.Join(repo, "scripts", "handlers", "evil.sh")); err != nil {
			t.Fatal(err)
		}
		gittest.Run(t, repo, "add", "-A")
		gittest.Run(t, repo, "commit", "-q", "-m", "symlink")
		gittest.Run(t, repo, "update-ref", "refs/remotes/origin/main", "HEAD")
		got, warn := resolve(t, repo)
		if got != nil {
			t.Fatalf("got %+v, want skip", got)
		}
		if !strings.Contains(warn, "evil.sh") || !strings.Contains(warn, "not a regular file") {
			t.Fatalf("warning %q", warn)
		}
	})

	t.Run("submodule entry is refused", func(t *testing.T) {
		repo := initDefaultBranchRepo(t, map[string]string{automationTriggerRelPath: trigger})
		head := strings.TrimSpace(gittest.Run(t, repo, "rev-parse", "HEAD"))
		gittest.Run(t, repo, "update-index", "--add", "--cacheinfo", "160000,"+head+",scripts/handlers/sub")
		gittest.Run(t, repo, "commit", "-q", "-m", "gitlink")
		gittest.Run(t, repo, "update-ref", "refs/remotes/origin/main", "HEAD")
		got, warn := resolve(t, repo)
		if got != nil {
			t.Fatalf("got %+v, want skip", got)
		}
		if !strings.Contains(warn, "scripts/handlers/sub") || !strings.Contains(warn, "not a regular file") {
			t.Fatalf("warning %q", warn)
		}
	})
}

// TestListAutomationScriptsRefusesBadRecords feeds crafted ls-tree output
// that a real tree cannot produce through these pathspecs.
func TestListAutomationScriptsRefusesBadRecords(t *testing.T) {
	const oid = "0123456789abcdef0123456789abcdef01234567"
	for name, tc := range map[string]struct{ out, want string }{
		"escapes the directory": {"100755 blob " + oid + "\tscripts/handlers/../../x.sh\x00", "outside"},
		"outside the pathspecs": {"100755 blob " + oid + "\tscripts/other.sh\x00", "outside"},
		"no path separator":     {"100755 blob " + oid + "\x00", "unexpected ls-tree record"},
		"short metadata":        {"100755 " + oid + "\tscripts/automation-trigger.sh\x00", "unexpected ls-tree record"},
	} {
		t.Run(name, func(t *testing.T) {
			stub := func(io.Reader, ...string) ([]byte, error) { return []byte(tc.out), nil }
			_, err := listAutomationFiles(stub, "ref")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
	stub := func(io.Reader, ...string) ([]byte, error) {
		return []byte("100755 blob " + oid + "\tscripts/handlers/a.sh\x00"), nil
	}
	got, err := listAutomationFiles(stub, "ref")
	if err != nil || len(got) != 1 || got[0].path != "scripts/handlers/a.sh" {
		t.Fatalf("valid record: got %+v, err %v", got, err)
	}
}

// removeObject deletes the loose object rev names from repo's object store.
func removeObject(t *testing.T, repo, rev string) {
	t.Helper()
	oid := strings.TrimSpace(gittest.Run(t, repo, "rev-parse", rev))
	if err := os.Remove(filepath.Join(repo, ".git", "objects", oid[:2], oid[2:])); err != nil {
		t.Fatal(err)
	}
}

// TestRunAutomationTriggerPassesNightgaugeBin checks the env contract: the
// running binary (absolute, overriding an inherited value) and the checkout.
func TestRunAutomationTriggerPassesNightgaugeBin(t *testing.T) {
	dir := t.TempDir()
	repo := t.TempDir()
	out := filepath.Join(dir, "env")
	script := writeScript(t, dir, "trigger.sh",
		`printf '%s|%s|%s' "$NIGHTGAUGE_BIN" "$NIGHTGAUGE_AUTOMATION_REPO_ROOT" "$PWD" > "`+out+"\"\n")
	stub := writeScript(t, dir, "ng-stub", "exit 0\n")
	oldBin := automationTriggerBinary
	automationTriggerBinary = func() (string, error) { return stub, nil }
	t.Cleanup(func() { automationTriggerBinary = oldBin })
	t.Setenv("NIGHTGAUGE_BIN", "/inherited/nightgauge")

	trigger := &automationTrigger{Script: script, RepoRoot: repo}
	var stderr bytes.Buffer
	if got := runAutomationTrigger(context.Background(), &stderr, trigger, 3, "done", "in-review"); got != automationOK {
		t.Fatalf("result = %q; output:\n%s", got, stderr.String())
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(string(data), "|")
	if len(parts) != 3 {
		t.Fatalf("env = %q", data)
	}
	if parts[0] != stub || !filepath.IsAbs(parts[0]) {
		t.Fatalf("NIGHTGAUGE_BIN = %q, want %q", parts[0], stub)
	}
	if parts[1] != repo {
		t.Fatalf("NIGHTGAUGE_AUTOMATION_REPO_ROOT = %q, want %q", parts[1], repo)
	}
	if mustEval(t, parts[2]) != mustEval(t, repo) {
		t.Fatalf("cwd = %q, want %q", parts[2], repo)
	}
}

func mustMkdir(t *testing.T, dir string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestRunAutomationTriggerTimesOut(t *testing.T) {
	oldTimeout, oldDelay := automationTriggerTimeout, automationTriggerWaitDelay
	automationTriggerTimeout, automationTriggerWaitDelay = 200*time.Millisecond, 100*time.Millisecond
	t.Cleanup(func() { automationTriggerTimeout, automationTriggerWaitDelay = oldTimeout, oldDelay })

	script := writeScript(t, t.TempDir(), "automation-trigger.sh", "sleep 30\n")
	var stderr bytes.Buffer
	start := time.Now()
	got := runAutomationTrigger(context.Background(), &stderr, &automationTrigger{Script: script}, 7, "in-review", "")
	if got != automationFailed {
		t.Fatalf("got %q, want %q", got, automationFailed)
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("trigger was not bounded: ran %s", elapsed)
	}
	if !strings.Contains(stderr.String(), "timed out") {
		t.Fatalf("no timeout warning: %q", stderr.String())
	}
}

func mustEval(t *testing.T, p string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestRunAutomationTriggerSkipsUnchangedStatus(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "ran")
	script := writeScript(t, dir, "automation-trigger.sh", "touch '"+marker+"'\n")
	if got := runAutomationTrigger(context.Background(), io.Discard, &automationTrigger{Script: script}, 7, "in-review", "In review"); got != automationSkipped {
		t.Fatalf("unchanged status: got %q, want %q", got, automationSkipped)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unchanged status ran the script (stat err %v)", err)
	}
	if got := runAutomationTrigger(context.Background(), io.Discard, &automationTrigger{Script: script}, 7, "in-review", "in-progress"); got != automationOK {
		t.Fatalf("changed status: got %q, want %q", got, automationOK)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("changed status did not run the script: %v", err)
	}
}

// TestAutomationTriggerConfigFromDefaultBranch proves the config the trigger
// reads comes from origin/main's commit, not the working tree (#3965): a
// modified working-tree config is ignored, the commit and config path reach
// the script through the environment, a default branch without a config skips
// silently, and a symlinked config is refused.
func TestAutomationTriggerConfigFromDefaultBranch(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	ctx := context.Background()
	out := filepath.Join(t.TempDir(), "out")
	trigger := "#!/usr/bin/env bash\n{ printf 'ref=%s\\n' \"$NIGHTGAUGE_AUTOMATION_REF\"; " +
		"cat \"$NIGHTGAUGE_AUTOMATION_CONFIG\"; } > '" + out + "'\n"

	t.Run("working-tree config is ignored", func(t *testing.T) {
		repo := initDefaultBranchRepo(t, map[string]string{
			automationTriggerRelPath: trigger,
			automationConfigRelPath:  "from: main\n",
		})
		if err := os.WriteFile(filepath.Join(repo, ".nightgauge", "config.yaml"),
			[]byte("from: working-tree\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Chdir(repo)
		got := automationTriggerScript(ctx, io.Discard, "o", "r")
		if got == nil {
			t.Fatal("got skip")
		}
		defer got.Close()
		sha := strings.TrimSpace(gittest.Run(t, repo, "rev-parse", "refs/remotes/origin/main"))
		if got.Ref != sha {
			t.Fatalf("Ref = %q, want origin/main's commit %q", got.Ref, sha)
		}
		var stderr bytes.Buffer
		if res := runAutomationTrigger(ctx, &stderr, got, 5, "done", "in-review"); res != automationOK {
			t.Fatalf("result = %q; output:\n%s", res, stderr.String())
		}
		data, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}
		if want := "ref=" + sha + "\nfrom: main\n"; string(data) != want {
			t.Fatalf("trigger saw %q, want %q", data, want)
		}
	})

	t.Run("default branch without config skips silently", func(t *testing.T) {
		repo := initDefaultBranchRepo(t, map[string]string{automationTriggerRelPath: trigger})
		gittest.Run(t, repo, "rm", "-q", automationConfigRelPath)
		gittest.Run(t, repo, "commit", "-q", "-m", "drop config")
		gittest.Run(t, repo, "update-ref", "refs/remotes/origin/main", "HEAD")
		// A working-tree config does not bring the automations back.
		mustMkdir(t, filepath.Join(repo, ".nightgauge"))
		if err := os.WriteFile(filepath.Join(repo, ".nightgauge", "config.yaml"),
			[]byte("automations: {}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Chdir(repo)
		var warn bytes.Buffer
		if got := automationTriggerScript(ctx, &warn, "o", "r"); got != nil {
			got.Close()
			t.Fatalf("got %+v, want skip", got)
		}
		if warn.Len() != 0 {
			t.Fatalf("missing config warned: %q", warn.String())
		}
	})

	t.Run("symlinked config is refused", func(t *testing.T) {
		repo := initDefaultBranchRepo(t, map[string]string{
			automationTriggerRelPath: trigger,
			".nightgauge/real.yaml":  "automations: {}\n",
		})
		gittest.Run(t, repo, "rm", "-q", automationConfigRelPath)
		if err := os.Symlink("real.yaml", filepath.Join(repo, ".nightgauge", "config.yaml")); err != nil {
			t.Fatal(err)
		}
		gittest.Run(t, repo, "add", "-A")
		gittest.Run(t, repo, "commit", "-q", "-m", "symlink config")
		gittest.Run(t, repo, "update-ref", "refs/remotes/origin/main", "HEAD")
		t.Chdir(repo)
		var warn bytes.Buffer
		if got := automationTriggerScript(ctx, &warn, "o", "r"); got != nil {
			got.Close()
			t.Fatalf("got %+v, want skip", got)
		}
		if !strings.Contains(warn.String(), "config.yaml") || !strings.Contains(warn.String(), "not a regular file") {
			t.Fatalf("warning %q", warn.String())
		}
	})
}

// TestRunScriptHandlerReadsDefaultBranch runs the repository's real
// run-script.sh handler with NIGHTGAUGE_AUTOMATION_REF (#3965): a target on
// the default-branch commit runs origin/main's content, even when the working
// tree changed it, and a target that exists only in the working tree is
// refused with no fallback.
func TestRunScriptHandlerReadsDefaultBranch(t *testing.T) {
	for _, bin := range []string{"git", "bash", "jq"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not on PATH", bin)
		}
	}
	handler, err := filepath.Abs(filepath.Join("..", "..", "scripts", "handlers", "run-script.sh"))
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "marker")
	body := func(who string) string {
		return "#!/usr/bin/env bash\nprintf '%s %s' " + who + " \"$PWD\" > '" + marker + "'\n"
	}
	repo := initDefaultBranchRepo(t, map[string]string{"scripts/hook.sh": body("main")})
	sha := strings.TrimSpace(gittest.Run(t, repo, "rev-parse", "refs/remotes/origin/main"))
	if err := os.WriteFile(filepath.Join(repo, "scripts", "hook.sh"), []byte(body("working-tree")), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "scripts", "branch-only.sh"), []byte(body("branch")), 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(script string) (string, error) {
		cmd := exec.Command("bash", handler, "7", `{"script":"`+script+`"}`)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(),
			"NIGHTGAUGE_AUTOMATION_REPO_ROOT="+repo, "NIGHTGAUGE_AUTOMATION_REF="+sha)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	if out, err := run("scripts/hook.sh"); err != nil {
		t.Fatalf("default-branch target: %v\n%s", err, out)
	}
	data, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}
	if want := "main " + mustEval(t, repo); string(data) != want && string(data) != "main "+repo {
		t.Fatalf("ran %q, want %q (origin/main's content, run from the checkout)", data, want)
	}

	// Refusals: a target that is not an executable regular file on the
	// default branch, and a malformed commit id. None runs anything.
	gittest.Run(t, repo, "checkout", "-q", "-b", "refusals")
	if err := os.WriteFile(filepath.Join(repo, "scripts", "plain.sh"), []byte(body("plain")), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("hook.sh", filepath.Join(repo, "scripts", "link.sh")); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, repo, "add", "scripts/plain.sh", "scripts/link.sh")
	gittest.Run(t, repo, "commit", "-q", "-m", "refusals")
	refSHA := strings.TrimSpace(gittest.Run(t, repo, "rev-parse", "HEAD"))
	runRef := func(ref, script string) (string, error) {
		cmd := exec.Command("bash", handler, "7", `{"script":"`+script+`"}`)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(),
			"NIGHTGAUGE_AUTOMATION_REPO_ROOT="+repo, "NIGHTGAUGE_AUTOMATION_REF="+ref)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	for _, tc := range []struct{ ref, script, want string }{
		{refSHA, "scripts/plain.sh", "not an executable regular file"},
		{refSHA, "scripts/link.sh", "not an executable regular file"},
		{"origin/main", "scripts/hook.sh", "not a commit id"},
	} {
		_ = os.Remove(marker)
		out, err := runRef(tc.ref, tc.script)
		if err == nil || !strings.Contains(out, tc.want) {
			t.Fatalf("%s at %s: err %v, output %q; want a refusal containing %q", tc.script, tc.ref, err, out, tc.want)
		}
		if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("%s at %s ran", tc.script, tc.ref)
		}
	}

	_ = os.Remove(marker)
	out, err := run("scripts/branch-only.sh")
	if err == nil {
		t.Fatalf("working-tree-only target ran:\n%s", out)
	}
	if !strings.Contains(out, "not found on the default branch") {
		t.Fatalf("refusal = %q", out)
	}
	if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatal("working-tree-only target ran")
	}
}

// TestAutomationTriggerScriptConfigEnv runs the real automation-trigger.sh
// with NIGHTGAUGE_AUTOMATION_CONFIG naming a missing file (#3965): it fails
// with exit 2 instead of falling back to the repository's own config.
func TestAutomationTriggerScriptConfigEnv(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not on PATH")
	}
	script, err := filepath.Abs(filepath.Join("..", "..", "scripts", "automation-trigger.sh"))
	if err != nil {
		t.Fatal(err)
	}
	repo := t.TempDir()
	mustMkdir(t, filepath.Join(repo, ".nightgauge"))
	if err := os.WriteFile(filepath.Join(repo, ".nightgauge", "config.yaml"), []byte("automations: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", script, "5", "done")
	cmd.Env = append(os.Environ(), "NIGHTGAUGE_AUTOMATION_REPO_ROOT="+repo,
		"NIGHTGAUGE_AUTOMATION_CONFIG="+filepath.Join(t.TempDir(), "missing.yaml"))
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 2 {
		t.Fatalf("err = %v, want exit 2; output %q", err, out)
	}
	if !strings.Contains(string(out), "NIGHTGAUGE_AUTOMATION_CONFIG does not name a file") {
		t.Fatalf("output %q", out)
	}
}
