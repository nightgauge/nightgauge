package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Automation trigger results reported in `project sync-status --json`.
const (
	automationSkipped = "skipped"
	automationOK      = "ok"
	automationFailed  = "failed"
)

// automationTriggerTimeout bounds the trigger script. Callers such as the
// extension's in-review park run sync-status under a 60s limit, so the trigger
// stays well below it; the status write is already done. Vars so tests can
// shorten them.
var (
	automationTriggerTimeout   = 30 * time.Second
	automationTriggerWaitDelay = 2 * time.Second
)

// automationTriggerRelPath is the trigger script's path inside a repository.
const automationTriggerRelPath = "scripts/automation-trigger.sh"

// automationTriggerScript resolves the status-change automation script (#3959)
// of the git repository holding the working directory. It returns "" when the
// working directory is not in a git repository, the repository has no
// scripts/automation-trigger.sh (no automations), or the repository's origin
// names a different owner/repo than the issue's, or origin is missing or unparseable (fail closed): the script reads the issue
// from its own repository, so running it for another one would act on the
// wrong issue. A stat error other than not-exist is a warning on stderr. A
// package var so tests can substitute it.
var automationTriggerScript = func(ctx context.Context, stderr io.Writer, owner, repo string) string {
	out, err := exec.CommandContext(ctx, "git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return ""
	}
	top := strings.TrimSpace(string(out))
	if top == "" {
		return ""
	}
	script := filepath.Join(top, filepath.FromSlash(automationTriggerRelPath))
	info, statErr := os.Stat(script)
	if statErr != nil {
		if !errors.Is(statErr, os.ErrNotExist) {
			fmt.Fprintf(stderr, "warning: automation trigger not run: %v\n", statErr)
		}
		return ""
	}
	if info.IsDir() {
		return ""
	}
	origin, oErr := exec.CommandContext(ctx, "git", "-C", top, "remote", "get-url", "origin").Output()
	if oErr != nil {
		fmt.Fprintf(stderr, "warning: automation trigger not run: cannot read the origin remote: %v\n", oErr)
		return ""
	}
	slug := originSlug(string(origin))
	if slug == "" {
		fmt.Fprintf(stderr, "warning: automation trigger not run: origin %q is not an owner/repo remote\n", strings.TrimSpace(string(origin)))
		return ""
	}
	if !strings.EqualFold(slug, owner+"/"+repo) {
		return ""
	}
	return script
}

// originSlug returns "owner/name" for a GitHub-style remote URL, or "".
func originSlug(url string) string {
	u := strings.TrimSuffix(strings.TrimSuffix(strings.TrimSpace(url), "/"), ".git")
	if i := strings.Index(u, "://"); i >= 0 {
		u = u[i+3:]
		if j := strings.Index(u, "/"); j >= 0 {
			u = u[j+1:]
		} else {
			return ""
		}
	} else if i := strings.Index(u, ":"); i >= 0 {
		u = u[i+1:]
	} else {
		return ""
	}
	if strings.Count(u, "/") != 1 {
		return ""
	}
	return u
}

// previousStatusToken reads the issue's current board status, folded to the
// token form automation triggers use ("In progress" → "in-progress"). It is
// best-effort: an unreadable or empty status yields "" (a warning on stderr
// for a read error), which the trigger script treats as "no previous status".
func previousStatusToken(ctx context.Context, stderr io.Writer, reader boardItemReader, owner, repo string, issue int) string {
	item, err := reader.GetItemWithoutRelations(ctx, owner, repo, issue)
	if err != nil {
		fmt.Fprintf(stderr, "warning: could not read the previous status of #%d for automation triggers: %v\n", issue, err)
		return ""
	}
	if item == nil {
		return ""
	}
	return statusTokenFold(item.Status)
}

// statusTokenFold folds a status label or token to the token form
// ("In progress" → "in-progress").
func statusTokenFold(s string) string {
	return strings.ReplaceAll(strings.ToLower(strings.TrimSpace(s)), " ", "-")
}

// runAutomationTrigger runs the trigger script for a status change that has
// already been written. It is skipped when the known previous status equals
// the new one. All script output goes to stderr so `--json` stdout
// stays parseable. A failure is a warning only: the status write is kept.
func runAutomationTrigger(ctx context.Context, stderr io.Writer, script string, issue int, newStatus, prevStatus string) string {
	if script == "" {
		return automationSkipped
	}
	// A re-sync to the status the issue already held is not a status change:
	// board-wide syncs and repairs must not fire automations again.
	if prevStatus != "" && statusTokenFold(prevStatus) == statusTokenFold(newStatus) {
		return automationSkipped
	}
	runCtx, cancel := context.WithTimeout(ctx, automationTriggerTimeout)
	defer cancel()
	cmd := exec.CommandContext(runCtx, "bash", script, strconv.Itoa(issue), newStatus, prevStatus)
	cmd.Stdout = stderr
	cmd.Stderr = stderr
	// A handler child that keeps the output pipes open must not hold the verb
	// past the deadline.
	cmd.WaitDelay = automationTriggerWaitDelay
	if err := cmd.Run(); err != nil {
		if runCtx.Err() == context.DeadlineExceeded {
			fmt.Fprintf(stderr, "warning: automation trigger for #%d timed out after %s (status change kept)\n", issue, automationTriggerTimeout)
			return automationFailed
		}
		fmt.Fprintf(stderr, "warning: automation trigger failed for #%d (status change kept): %v\n", issue, err)
		return automationFailed
	}
	return automationOK
}
