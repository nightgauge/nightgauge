package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	gh "github.com/nightgauge/nightgauge/internal/github"
	"github.com/nightgauge/nightgauge/internal/github/githubtest"
)

// syncStatusAutomationRun drives `project sync-status` end to end (#3959): the
// board read comes from a fake forge, the Status write and the trigger script
// are stubs that append to one event log, so the test sees their order and the
// trigger's argv. It returns stdout, stderr, the event log and the verb error.
func syncStatusAutomationRun(t *testing.T, scriptBody string, args ...string) (string, string, []string, error) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Chdir(t.TempDir())

	forge := githubtest.New(t, map[int]githubtest.Issue{42: {Status: "In progress"}})
	client := forge.Client()
	stubFollowupClient(t, client, nil)

	dir := t.TempDir()
	events := filepath.Join(dir, "events")
	var trigger *automationTrigger
	if scriptBody != "" {
		trigger = &automationTrigger{}
		trigger.Script = writeScript(t, dir, "automation-trigger.sh",
			`echo "trigger $*" >> "`+events+`"`+"\necho script-output\n"+scriptBody)
	}
	prevScript, prevWrite := automationTriggerScript, syncStatusWrite
	automationTriggerScript = func(context.Context, io.Writer, string, string) *automationTrigger {
		return trigger
	}
	syncStatusWrite = func(_ context.Context, _ *gh.Client, owner, repo string, project, issue int, status string) error {
		f, err := os.OpenFile(events, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = f.WriteString("write " + owner + "/" + repo + " #" + strconv.Itoa(issue) + " " + status + "\n")
		return err
	}
	t.Cleanup(func() { automationTriggerScript, syncStatusWrite = prevScript, prevWrite })

	cmd := rootCmd()
	var stderr bytes.Buffer
	cmd.SetOut(&stderr)
	cmd.SetErr(&stderr)
	cmd.SetArgs(append([]string{"project", "sync-status"}, args...))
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
	stdout, stderr, log, err := syncStatusAutomationRun(t, "exit 0\n",
		"42", "done", "--repo", "acme/widgets", "--project", "7", "--json")
	if err != nil {
		t.Fatalf("sync-status: %v\nstderr: %s", err, stderr)
	}
	want := []string{"write acme/widgets #42 done", "trigger 42 done in-progress"}
	if strings.Join(log, "|") != strings.Join(want, "|") {
		t.Fatalf("events = %q, want %q (write first, then the trigger with the board's previous status)", log, want)
	}
	if got := automationField(t, stdout); got != automationOK {
		t.Fatalf("automation = %q, want %q", got, automationOK)
	}
	if !strings.Contains(stderr, "script-output") {
		t.Fatalf("trigger output not on stderr: %q", stderr)
	}
}

func TestProjectSyncStatusTriggerFailureKeepsStatus(t *testing.T) {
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
