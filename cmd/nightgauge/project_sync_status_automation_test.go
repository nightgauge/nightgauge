package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	gh "github.com/nightgauge/nightgauge/internal/github"
	"github.com/nightgauge/nightgauge/internal/github/githubtest"
	"github.com/nightgauge/nightgauge/internal/gittest"
)

// syncStatusAutomationRun drives `project sync-status` end to end (#3959): the
// board read comes from a fake forge, the Status write and the trigger script
// are stubs that append to one event log, so the test sees their order and the
// trigger's argv. It returns stdout, stderr, the event log and the verb error.
func syncStatusAutomationRun(t *testing.T, scriptBody string, args ...string) (string, string, []string, error) {
	t.Helper()
	dir := t.TempDir()
	events := filepath.Join(dir, "events")
	var trigger *automationTrigger
	if scriptBody != "" {
		trigger = &automationTrigger{}
		trigger.Script = writeScript(t, dir, "automation-trigger.sh",
			`echo "trigger $*" >> "`+events+`"`+"\necho script-output\n"+scriptBody)
	}
	prevScript := automationTriggerScript
	automationTriggerScript = func(context.Context, io.Writer, string, string) *automationTrigger {
		return trigger
	}
	t.Cleanup(func() { automationTriggerScript = prevScript })
	return syncStatusVerbRun(t, t.TempDir(), events, args...)
}

// syncStatusVerbRun runs `project sync-status` from workDir with the board
// read served by a fake forge (#42 at "In progress") and the Status write
// stubbed to append "write ..." to events. It leaves automationTriggerScript
// as the caller set it. It returns stdout, stderr, the event log and the verb
// error.
func syncStatusVerbRun(t *testing.T, workDir, events string, args ...string) (string, string, []string, error) {
	t.Helper()
	return statusVerbRun(t, "sync-status", "In progress", workDir, events, args...)
}

// statusVerbRun runs `project <verb>` (sync-status or move-status, which share
// one status-write path, #3965) from workDir with #42 at boardStatus on a fake
// forge and the Status write stubbed to append "write ..." to events.
func statusVerbRun(t *testing.T, verb, boardStatus, workDir, events string, args ...string) (string, string, []string, error) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Chdir(workDir)

	forge := githubtest.New(t, map[int]githubtest.Issue{42: {Status: boardStatus}})
	client := forge.Client()
	stubFollowupClient(t, client, nil)

	prevWrite := syncStatusWrite
	// The write returns the status it replaced, as SyncStatusReturningPrevious
	// does from its one item lookup (#3670).
	syncStatusWrite = func(_ context.Context, _ *gh.Client, owner, repo string, project, issue int, status string) (string, error) {
		f, err := os.OpenFile(events, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			return "", err
		}
		defer f.Close()
		_, err = f.WriteString("write " + owner + "/" + repo + " #" + strconv.Itoa(issue) + " " + status + "\n")
		previous := boardStatus
		if stubbedPreviousStatus != "" {
			previous = stubbedPreviousStatus
		}
		return previous, err
	}
	t.Cleanup(func() { syncStatusWrite = prevWrite })

	cmd := rootCmd()
	var stderr bytes.Buffer
	cmd.SetOut(&stderr)
	cmd.SetErr(&stderr)
	cmd.SetArgs(append([]string{"project", verb}, args...))
	var runErr error
	stdout := captureStdout(t, func() { runErr = cmd.Execute() })

	var log []string
	if data, err := os.ReadFile(events); err == nil {
		log = strings.Split(strings.TrimSpace(string(data)), "\n")
	} else if !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return stdout, stderr.String(), log, runErr
}

// stubbedPreviousStatus, when set, is the previous status the stubbed write
// returns instead of the fake forge's, so a test can tell the write's return
// value from a second board read (#3670).
var stubbedPreviousStatus string

func stubPreviousStatus(t *testing.T, s string) {
	t.Helper()
	stubbedPreviousStatus = s
	t.Cleanup(func() { stubbedPreviousStatus = "" })
}

// automationField parses --json stdout, which must hold exactly one JSON
// object: trigger output on stdout would break it.
func automationField(t *testing.T, stdout string) string {
	t.Helper()
	var out map[string]interface{}
	if err := json.Unmarshal([]byte(stdout), &out); err != nil {
		t.Fatalf("--json stdout is not one JSON object: %v\n%s", err, stdout)
	}
	got, _ := out["automation"].(string)
	return got
}

func TestProjectSyncStatusRunsTriggerAfterWrite(t *testing.T) {
	stubPreviousStatus(t, "Ready")
	stdout, stderr, log, err := syncStatusAutomationRun(t, "exit 0\n",
		"42", "done", "--repo", "acme/widgets", "--project", "7", "--json")
	if err != nil {
		t.Fatalf("sync-status: %v\nstderr: %s", err, stderr)
	}
	want := []string{"write acme/widgets #42 done", "trigger 42 done ready"}
	if strings.Join(log, "|") != strings.Join(want, "|") {
		t.Fatalf("events = %q, want %q (write first, then the trigger with the status the write replaced)", log, want)
	}
	if got := automationField(t, stdout); got != automationOK {
		t.Fatalf("automation = %q, want %q", got, automationOK)
	}
	if !strings.Contains(stderr, "script-output") {
		t.Fatalf("trigger output not on stderr: %q", stderr)
	}
}

func TestProjectSyncStatusTriggerFailureKeepsStatus(t *testing.T) {
	stubPreviousStatus(t, "Ready") // --only-from wins over the write's previous status
	stdout, stderr, log, err := syncStatusAutomationRun(t, "exit 1\n",
		"42", "done", "--repo", "acme/widgets", "--project", "7",
		"--only-from", "In progress", "--json")
	if err != nil {
		t.Fatalf("a trigger failure failed the verb: %v\nstderr: %s", err, stderr)
	}
	want := []string{"write acme/widgets #42 done", "trigger 42 done in-progress"}
	if strings.Join(log, "|") != strings.Join(want, "|") {
		t.Fatalf("events = %q, want %q (--only-from is the previous status)", log, want)
	}
	if got := automationField(t, stdout); got != automationFailed {
		t.Fatalf("automation = %q, want %q", got, automationFailed)
	}
	if !strings.Contains(stderr, "status change kept") {
		t.Fatalf("no failure warning: %q", stderr)
	}
}

func TestProjectSyncStatusWithoutTriggerScript(t *testing.T) {
	stdout, stderr, log, err := syncStatusAutomationRun(t, "",
		"42", "done", "--repo", "acme/widgets", "--project", "7", "--json")
	if err != nil {
		t.Fatalf("sync-status: %v\nstderr: %s", err, stderr)
	}
	if strings.Join(log, "|") != "write acme/widgets #42 done" {
		t.Fatalf("events = %q, want only the write", log)
	}
	if got := automationField(t, stdout); got != automationSkipped {
		t.Fatalf("automation = %q, want %q", got, automationSkipped)
	}
}

// TestProjectSyncStatusInvokesRepoTriggerScript composes the real resolver
// with the verb (#3959): automationTriggerScript is not stubbed. With a
// matching origin the verb must find scripts/automation-trigger.sh on the
// checkout's origin/main and call a copy of it, run from origin/main's tree
// and never from the checkout (#3966), with the issue number, the new status
// and the previous status. With a foreign origin the origin gate skips the
// script silently: only the write happens, automation is skipped, and no
// "automation trigger not run" warning is printed (#3993).
func TestProjectSyncStatusInvokesRepoTriggerScript(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	for _, tc := range []struct {
		name, origin string
		wantRun      bool
	}{
		{"matching origin runs the script", "git@github.com:acme/widgets.git", true},
		{"other origin skips the script", "git@github.com:acme/other.git", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := t.TempDir()
			gittest.InitRepo(t, repo, "-q", "-b", "main")
			gittest.Run(t, repo, "remote", "add", "origin", tc.origin)
			scripts := filepath.Join(repo, "scripts")
			if err := os.MkdirAll(scripts, 0o755); err != nil {
				t.Fatal(err)
			}
			events := filepath.Join(t.TempDir(), "events")
			script := writeScript(t, scripts, "automation-trigger.sh",
				`printf 'trigger\t%s\t%s\n' "$0" "$*" >> "`+events+`"`+"\n")
			// Without a default-branch config there are no automations (#3965).
			if err := os.MkdirAll(filepath.Join(repo, ".nightgauge"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(repo, ".nightgauge", "config.yaml"), []byte("owner: acme\nrepo: widgets\nautomations: {}\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			gittest.Run(t, repo, "add", "-A")
			gittest.Run(t, repo, "commit", "-q", "-m", "init")
			gittest.Run(t, repo, "update-ref", "refs/remotes/origin/main", "HEAD")
			gittest.Run(t, repo, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")

			stdout, stderr, log, err := syncStatusVerbRun(t, repo, events,
				"42", "done", "--repo", "acme/widgets", "--project", "7", "--json")
			if err != nil {
				t.Fatalf("sync-status: %v\nstderr: %s", err, stderr)
			}
			if len(log) == 0 || log[0] != "write acme/widgets #42 done" {
				t.Fatalf("events = %q, want the write first", log)
			}
			if !tc.wantRun {
				if len(log) != 1 {
					t.Fatalf("events = %q, want only the write (origin names another repository)", log)
				}
				if got := automationField(t, stdout); got != automationSkipped {
					t.Fatalf("automation = %q, want %q", got, automationSkipped)
				}
				if strings.Contains(stderr, "automation trigger not run") {
					t.Fatalf("foreign origin printed a not-run warning: %q", stderr)
				}
				return
			}
			if len(log) != 2 {
				t.Fatalf("events = %q, want the write then one trigger call", log)
			}
			// Tab-separated so a temp path with spaces still parses.
			fields := strings.Split(log[1], "\t")
			if len(fields) != 3 || fields[0] != "trigger" {
				t.Fatalf("trigger line = %q, want \"trigger <script> 42 done in-progress\"", log[1])
			}
			ran := fields[1]
			if filepath.Base(ran) != "automation-trigger.sh" {
				t.Fatalf("trigger ran %q, want origin/main's automation-trigger.sh", ran)
			}
			if ran == script || strings.HasPrefix(ran, repo+string(filepath.Separator)) ||
				strings.HasPrefix(ran, mustEval(t, repo)+string(filepath.Separator)) {
				t.Fatalf("trigger ran %q from the checkout, want a copy of origin/main's tree", ran)
			}
			if args := fields[2]; args != "42 done in-progress" {
				t.Fatalf("trigger args = %q, want %q", args, "42 done in-progress")
			}
			if got := automationField(t, stdout); got != automationOK {
				t.Fatalf("automation = %q, want %q", got, automationOK)
			}
		})
	}
}
