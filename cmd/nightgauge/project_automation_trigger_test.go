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
	if got := runAutomationTrigger(context.Background(), &stderr, "", 7, "in-review", ""); got != automationSkipped {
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
	if got := runAutomationTrigger(context.Background(), &stderr, script, 42, "in-review", "in-progress"); got != automationOK {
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
	if got := runAutomationTrigger(context.Background(), &stderr, script, 9, "done", ""); got != automationFailed {
		t.Fatalf("result = %q, want failed", got)
	}
	msg := stderr.String()
	if !strings.Contains(msg, "#9") || !strings.Contains(msg, "status change kept") {
		t.Fatalf("warning = %q", msg)
	}
}

func TestPreviousStatusToken(t *testing.T) {
	ctx := context.Background()
	if got := previousStatusToken(ctx, io.Discard, fakeItemReader{status: "In progress"}, "o", "r", 1); got != "in-progress" {
		t.Fatalf("got %q, want in-progress", got)
	}
	if got := previousStatusToken(ctx, io.Discard, fakeItemReader{err: errors.New("boom")}, "o", "r", 1); got != "" {
		t.Fatalf("got %q, want empty on read error", got)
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
	scripts := filepath.Join(repo, "scripts")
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

	// PATH: a stub nightgauge resolving the log path, plus the real yq/jq/bash
	// through symlinks, and no gh.
	bin := t.TempDir()
	logFile := filepath.Join(t.TempDir(), "automation.log")
	writeScript(t, bin, "nightgauge", "echo '"+logFile+"'\n")
	for _, tool := range []string{"bash", "yq", "jq", "date", "dirname", "mkdir", "cat", "env", "basename", "sed", "tr", "head", "awk", "printf"} {
		if p, lookErr := exec.LookPath(tool); lookErr == nil {
			_ = os.Symlink(p, filepath.Join(bin, tool))
		}
	}
	t.Setenv("PATH", bin)

	script := filepath.Join(scripts, "automation-trigger.sh")
	var stderr bytes.Buffer
	if got := runAutomationTrigger(context.Background(), &stderr, script, 12, "in-review", "in-progress"); got != automationOK {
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
	if got := runAutomationTrigger(context.Background(), &stderr, script, 12, "done", "in-review"); got != automationOK {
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

func TestOriginSlug(t *testing.T) {
	for in, want := range map[string]string{
		"git@github.com:nightgauge/nightgauge.git\n": "nightgauge/nightgauge",
		"https://github.com/o/r":                     "o/r",
		"ssh://git@github.com/o/r.git":               "o/r",
		"/local/path":                                "",
		"https://github.com/o/r/":                    "o/r",
		"https://github.com/o/r/extra":               "",
	} {
		if got := originSlug(in); got != want {
			t.Errorf("originSlug(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestAutomationTriggerScriptResolution(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	ctx := context.Background()
	repo := t.TempDir()
	gittest.InitRepo(t, repo, "-q")
	gittest.Run(t, repo, "remote", "add", "origin", "git@github.com:o/r.git")
	t.Chdir(repo)

	if got := automationTriggerScript(ctx, io.Discard, "o", "r"); got != "" {
		t.Fatalf("no script: got %q", got)
	}
	if err := os.MkdirAll(filepath.Join(repo, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	want := writeScript(t, filepath.Join(repo, "scripts"), "automation-trigger.sh", "exit 0\n")
	got := automationTriggerScript(ctx, io.Discard, "O", "R")
	if gotReal, _ := filepath.EvalSymlinks(got); gotReal == "" || gotReal != mustEval(t, want) {
		t.Fatalf("matching target: got %q, want %q", got, want)
	}
	if got := automationTriggerScript(ctx, io.Discard, "o", "other"); got != "" {
		t.Fatalf("other target repository: got %q, want skip", got)
	}

	// Fail closed: an unparseable origin, or none at all, skips the script.
	gittest.Run(t, repo, "remote", "set-url", "origin", "/local/path")
	var warn bytes.Buffer
	if got := automationTriggerScript(ctx, &warn, "o", "r"); got != "" {
		t.Fatalf("unparseable origin: got %q, want skip", got)
	}
	if !strings.Contains(warn.String(), "not an owner/repo remote") {
		t.Fatalf("unparseable origin: no warning, stderr %q", warn.String())
	}
	gittest.Run(t, repo, "remote", "remove", "origin")
	warn.Reset()
	if got := automationTriggerScript(ctx, &warn, "o", "r"); got != "" {
		t.Fatalf("no origin: got %q, want skip", got)
	}
	if !strings.Contains(warn.String(), "cannot read the origin remote") {
		t.Fatalf("no origin: no warning, stderr %q", warn.String())
	}
}

func TestRunAutomationTriggerTimesOut(t *testing.T) {
	oldTimeout, oldDelay := automationTriggerTimeout, automationTriggerWaitDelay
	automationTriggerTimeout, automationTriggerWaitDelay = 200*time.Millisecond, 100*time.Millisecond
	t.Cleanup(func() { automationTriggerTimeout, automationTriggerWaitDelay = oldTimeout, oldDelay })

	script := writeScript(t, t.TempDir(), "automation-trigger.sh", "sleep 30\n")
	var stderr bytes.Buffer
	start := time.Now()
	got := runAutomationTrigger(context.Background(), &stderr, script, 7, "in-review", "")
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
	if got := runAutomationTrigger(context.Background(), io.Discard, script, 7, "in-review", "In review"); got != automationSkipped {
		t.Fatalf("unchanged status: got %q, want %q", got, automationSkipped)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unchanged status ran the script (stat err %v)", err)
	}
	if got := runAutomationTrigger(context.Background(), io.Discard, script, 7, "in-review", "in-progress"); got != automationOK {
		t.Fatalf("changed status: got %q, want %q", got, automationOK)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("changed status did not run the script: %v", err)
	}
}
