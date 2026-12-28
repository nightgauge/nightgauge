package main

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/gittest"
)

// moveStatusAutomationRun drives `project move-status` with the trigger
// stubbed as in syncStatusAutomationRun (#3965): #42 starts at "Ready" on a
// fake forge, the write and the trigger append to one event log.
func moveStatusAutomationRun(t *testing.T, scriptBody string, args ...string) (string, string, []string, error) {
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
	return statusVerbRun(t, "move-status", "Ready", t.TempDir(), events, args...)
}

// TestProjectMoveStatusRunsTriggerAfterWrite: the transition feature-dev makes
// (Ready → in-progress) writes the status, then runs the trigger with the
// board's previous status, exactly as sync-status does.
func TestProjectMoveStatusRunsTriggerAfterWrite(t *testing.T) {
	stdout, stderr, log, err := moveStatusAutomationRun(t, "exit 0\n",
		"42", "in-progress", "--repo", "acme/widgets", "--project", "7", "--json")
	if err != nil {
		t.Fatalf("move-status: %v\nstderr: %s", err, stderr)
	}
	want := []string{"write acme/widgets #42 in-progress", "trigger 42 in-progress ready"}
	if strings.Join(log, "|") != strings.Join(want, "|") {
		t.Fatalf("events = %q, want %q (write first, then the trigger)", log, want)
	}
	var out map[string]interface{}
	if err := json.Unmarshal([]byte(stdout), &out); err != nil {
		t.Fatalf("--json stdout is not one JSON object: %v\n%s", err, stdout)
	}
	if out["automation"] != automationOK || out["result"] != "moved" || out["projectNumber"] != float64(7) {
		t.Fatalf("--json = %v, want automation ok, result moved, projectNumber 7", out)
	}
	if !strings.Contains(stderr, "script-output") {
		t.Fatalf("trigger output not on stderr: %q", stderr)
	}
}

func TestProjectMoveStatusTriggerFailureKeepsStatus(t *testing.T) {
	stdout, stderr, log, err := moveStatusAutomationRun(t, "exit 1\n",
		"42", "in-progress", "--repo", "acme/widgets", "--project", "7", "--json")
	if err != nil {
		t.Fatalf("a trigger failure failed the verb: %v\nstderr: %s", err, stderr)
	}
	if len(log) != 2 || log[0] != "write acme/widgets #42 in-progress" {
		t.Fatalf("events = %q, want the write then the trigger", log)
	}
	if got := automationField(t, stdout); got != automationFailed {
		t.Fatalf("automation = %q, want %q", got, automationFailed)
	}
	if !strings.Contains(stderr, "status change kept") {
		t.Fatalf("no failure warning: %q", stderr)
	}
}

func TestProjectMoveStatusWithoutTriggerScript(t *testing.T) {
	stdout, stderr, log, err := moveStatusAutomationRun(t, "",
		"42", "in-progress", "--repo", "acme/widgets", "--project", "7", "--json")
	if err != nil {
		t.Fatalf("move-status: %v\nstderr: %s", err, stderr)
	}
	if strings.Join(log, "|") != "write acme/widgets #42 in-progress" {
		t.Fatalf("events = %q, want only the write", log)
	}
	if got := automationField(t, stdout); got != automationSkipped {
		t.Fatalf("automation = %q, want %q", got, automationSkipped)
	}
}

// TestProjectMoveStatusFiresMatchingTrigger composes the whole path with no
// stub but the Status write (#3965): move-status resolves the repository's
// real trigger, dispatch and run-script handler from origin/main, the
// trigger reads origin/main's config, matches its `trigger: in-progress`
// entry, and run-script.sh runs origin/main's copy of the target, which
// records that it fired. A non-matching trigger in the same config does not.
func TestProjectMoveStatusFiresMatchingTrigger(t *testing.T) {
	for _, bin := range []string{"git", "bash", "yq", "jq"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not on PATH", bin)
		}
	}
	src, err := filepath.Abs(filepath.Join("..", "..", "scripts"))
	if err != nil {
		t.Fatal(err)
	}
	fired := filepath.Join(t.TempDir(), "fired")
	files := map[string]string{
		"scripts/hook.sh": "#!/usr/bin/env bash\necho \"$1 #$AUTOMATION_ISSUE_NUMBER\" >> '" + fired + "'\n",
		automationConfigRelPath: `owner: acme
repo: widgets
automations:
  triggers:
    - name: "on-start"
      trigger: "in-progress"
      from: "ready"
      actions:
        - type: "run_script"
          script: "scripts/hook.sh"
          args: ["started"]
    - name: "on-review"
      trigger: "in-review"
      actions:
        - type: "run_script"
          script: "scripts/hook.sh"
          args: ["reviewed"]
`,
	}
	for _, rel := range []string{automationTriggerRelPath, automationDispatchRelPath, "scripts/handlers/run-script.sh"} {
		data, err := os.ReadFile(filepath.Join(src, strings.TrimPrefix(rel, "scripts/")))
		if err != nil {
			t.Fatal(err)
		}
		files[rel] = string(data)
	}
	repo := initDefaultBranchRepo(t, files)
	// The fake forge serves acme/widgets.
	gittest.Run(t, repo, "remote", "set-url", "origin", "git@github.com:acme/widgets.git")

	// PATH: the real tools only, and no gh and no nightgauge: the binary is
	// reached through NIGHTGAUGE_BIN, stubbed to print the audit log path.
	logFile := filepath.Join(t.TempDir(), "automation.log")
	stub := writeScript(t, t.TempDir(), "nightgauge-stub", "echo '"+logFile+"'\n")
	oldBin := automationTriggerBinary
	automationTriggerBinary = func() (string, error) { return stub, nil }
	t.Cleanup(func() { automationTriggerBinary = oldBin })
	bin := t.TempDir()
	for _, tool := range []string{"git", "bash", "yq", "jq", "date", "dirname", "mkdir", "mktemp",
		"chmod", "rm", "cat", "env", "basename", "sed", "tr", "head", "awk", "printf"} {
		if p, lookErr := exec.LookPath(tool); lookErr == nil {
			_ = os.Symlink(p, filepath.Join(bin, tool))
		}
	}
	t.Setenv("PATH", bin)

	stdout, stderr, log, err := statusVerbRun(t, "move-status", "Ready", repo,
		filepath.Join(t.TempDir(), "events"),
		"42", "in-progress", "--repo", "acme/widgets", "--project", "7", "--json")
	if err != nil {
		t.Fatalf("move-status: %v\nstderr: %s", err, stderr)
	}
	if len(log) != 1 || log[0] != "write acme/widgets #42 in-progress" {
		t.Fatalf("events = %q, want the write", log)
	}
	if got := automationField(t, stdout); got != automationOK {
		// The action's own output goes only to the audit log.
		audit, _ := os.ReadFile(logFile)
		t.Fatalf("automation = %q, want %q; stderr:\n%s\naudit log:\n%s", got, automationOK, stderr, audit)
	}
	data, err := os.ReadFile(fired)
	if err != nil {
		t.Fatalf("matching trigger did not fire: %v; stderr:\n%s", err, stderr)
	}
	if string(data) != "started #42\n" {
		t.Fatalf("fired = %q, want only the in-progress trigger", data)
	}
}
