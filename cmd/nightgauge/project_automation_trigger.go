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

	"github.com/nightgauge/nightgauge/internal/execution"
	gh "github.com/nightgauge/nightgauge/internal/github"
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

// Paths, inside the default branch's tree, of the scripts the trigger runs.
const (
	automationTriggerRelPath  = "scripts/automation-trigger.sh"
	automationDispatchRelPath = "scripts/automation-dispatch.sh"
	automationHandlersRelDir  = "scripts/handlers"
)

// automationTriggerBinary returns the running binary, passed to the trigger as
// NIGHTGAUGE_BIN (#3966): the extension runs a bundled binary that is not on
// PATH. A package var so tests can point it at a stub.
var automationTriggerBinary = os.Executable

// automationTrigger is a trigger script materialized from the default
// branch's tree. RepoRoot is the checkout it acts on. Close removes the
// materialized scripts; it is safe on a nil receiver.
type automationTrigger struct {
	Script   string
	RepoRoot string
	dir      string
}

// Close removes the materialized scripts.
func (t *automationTrigger) Close() {
	if t == nil || t.dir == "" {
		return
	}
	_ = os.RemoveAll(t.dir)
}

// automationTriggerScript resolves the status-change automation script (#3959)
// of the git repository holding the working directory. It returns nil (skip)
// when the working directory is not in a git repository, the repository's
// origin names a different owner/repo than the issue's, or origin is missing
// or not a forge remote (fail closed): the script reads the issue from its own
// repository, so running it for another one would act on the wrong issue.
//
// Trust (#3966): the trigger, dispatch and handler scripts are read from
// origin/<default>'s tree, never from the checked-out branch or working tree,
// so a branch cannot change what runs with the operator's credentials. A
// missing origin/<default> ref skips with a warning; a default branch without
// the trigger script has no automations and skips silently. A package var so
// tests can substitute it.
var automationTriggerScript = func(
	ctx context.Context, stderr io.Writer, owner, repo string,
) *automationTrigger {
	out, err := exec.CommandContext(ctx, "git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return nil
	}
	top := strings.TrimSpace(string(out))
	if top == "" {
		return nil
	}
	// gh.OriginSlug refuses local-path and file:// remotes, so a clone of a
	// clone cannot pass for the target. Its remote URL is not printed: an HTTPS
	// remote may carry a token in its userinfo.
	originOwner, originName, ok := gh.OriginSlug(top)
	if !ok {
		fmt.Fprintln(stderr,
			"warning: automation trigger not run: origin is missing or not an owner/repo forge remote")
		return nil
	}
	if !strings.EqualFold(originOwner, owner) || !strings.EqualFold(originName, repo) {
		return nil
	}
	git := func(args ...string) ([]byte, error) {
		return exec.CommandContext(ctx, "git", append([]string{"-C", top}, args...)...).Output()
	}
	def := execution.DetectDefaultBranch(top)
	ref := "refs/remotes/origin/" + def
	if _, err := git("rev-parse", "--verify", "--quiet", ref+"^{commit}"); err != nil {
		fmt.Fprintf(stderr,
			"warning: automation trigger not run: origin/%s is not available locally; "+
				"the trigger runs only from the default branch's tree\n", def)
		return nil
	}
	if _, err := git("cat-file", "-e", ref+":"+automationTriggerRelPath); err != nil {
		return nil // no automations on the default branch
	}
	paths := []string{automationTriggerRelPath, automationDispatchRelPath}
	handlers, err := git("ls-tree", "-r", "--name-only", ref, "--", automationHandlersRelDir)
	if err != nil {
		fmt.Fprintf(stderr, "warning: automation trigger not run: list handlers on origin/%s: %v\n", def, err)
		return nil
	}
	for _, h := range strings.Split(strings.TrimSpace(string(handlers)), "\n") {
		if h != "" {
			paths = append(paths, h)
		}
	}
	dir, err := os.MkdirTemp("", "nightgauge-automation-")
	if err != nil {
		fmt.Fprintf(stderr, "warning: automation trigger not run: %v\n", err)
		return nil
	}
	trigger := &automationTrigger{
		Script:   filepath.Join(dir, filepath.FromSlash(automationTriggerRelPath)),
		RepoRoot: top,
		dir:      dir,
	}
	for _, p := range paths {
		if err := materializeBlob(git, ref, p, dir); err != nil {
			if p == automationDispatchRelPath && errors.Is(err, errBlobMissing) {
				continue // the trigger reports a missing dispatcher itself
			}
			fmt.Fprintf(stderr,
				"warning: automation trigger not run: read %s from origin/%s: %v\n", p, def, err)
			trigger.Close()
			return nil
		}
	}
	return trigger
}

var errBlobMissing = errors.New("not in the tree")

// materializeBlob writes ref:rel under dir as an executable file.
func materializeBlob(git func(...string) ([]byte, error), ref, rel, dir string) error {
	if _, err := git("cat-file", "-e", ref+":"+rel); err != nil {
		return errBlobMissing
	}
	data, err := git("show", ref+":"+rel)
	if err != nil {
		return err
	}
	dst := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	return os.WriteFile(dst, data, 0o700)
}

// previousStatusToken reads the issue's current board status, folded to the
// token form automation triggers use ("In progress" → "in-progress"). It is
// best-effort: an unreadable or empty status yields "" (a warning on stderr
// for a read error), which the trigger script treats as "no previous status".
func previousStatusToken(
	ctx context.Context, stderr io.Writer, reader boardItemReader, owner, repo string, issue int,
) string {
	item, err := reader.GetItemWithoutRelations(ctx, owner, repo, issue)
	if err != nil {
		fmt.Fprintf(stderr,
			"warning: could not read the previous status of #%d for automation triggers: %v\n",
			issue, err)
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
func runAutomationTrigger(
	ctx context.Context, stderr io.Writer, trigger *automationTrigger, issue int, newStatus, prevStatus string,
) string {
	if trigger == nil || trigger.Script == "" {
		return automationSkipped
	}
	// A re-sync to the status the issue already held is not a status change:
	// board-wide syncs and repairs must not fire automations again.
	if prevStatus != "" && statusTokenFold(prevStatus) == statusTokenFold(newStatus) {
		return automationSkipped
	}
	runCtx, cancel := context.WithTimeout(ctx, automationTriggerTimeout)
	defer cancel()
	cmd := exec.CommandContext(runCtx, "bash", trigger.Script, strconv.Itoa(issue), newStatus, prevStatus)
	// The script no longer sits in the repository, so it is told the checkout
	// and runs from it; it calls the running binary, which may not be on PATH.
	// exec keeps the last duplicate, so these override inherited values.
	env := os.Environ()
	if trigger.RepoRoot != "" {
		cmd.Dir = trigger.RepoRoot
		env = append(env, "NIGHTGAUGE_AUTOMATION_REPO_ROOT="+trigger.RepoRoot)
	}
	if bin, err := automationTriggerBinary(); err != nil {
		fmt.Fprintf(stderr, "warning: automation trigger: cannot resolve the nightgauge binary: %v\n", err)
	} else if abs, absErr := filepath.Abs(bin); absErr != nil {
		fmt.Fprintf(stderr, "warning: automation trigger: cannot resolve the nightgauge binary: %v\n", absErr)
	} else {
		env = append(env, "NIGHTGAUGE_BIN="+abs)
	}
	cmd.Env = env
	cmd.Stdout = stderr
	cmd.Stderr = stderr
	// A handler child that keeps the output pipes open must not hold the verb
	// past the deadline.
	cmd.WaitDelay = automationTriggerWaitDelay
	if err := cmd.Run(); err != nil {
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			fmt.Fprintf(stderr,
				"warning: automation trigger for #%d timed out after %s (status change kept)\n",
				issue, automationTriggerTimeout)
			return automationFailed
		}
		fmt.Fprintf(stderr,
			"warning: automation trigger failed for #%d (status change kept): %v\n", issue, err)
		return automationFailed
	}
	return automationOK
}
