package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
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

// Paths, inside the default branch's tree, of the scripts the trigger runs and
// of the config that names its triggers and run_script targets (#3965).
const (
	automationConfigRelPath   = ".nightgauge/config.yaml"
	automationTriggerRelPath  = "scripts/automation-trigger.sh"
	automationDispatchRelPath = "scripts/automation-dispatch.sh"
	automationHandlersRelDir  = "scripts/handlers"
)

// automationTriggerBinary returns the running binary, passed to the trigger as
// NIGHTGAUGE_BIN (#3966): the extension runs a bundled binary that is not on
// PATH. A package var so tests can point it at a stub.
var automationTriggerBinary = os.Executable

// automationTrigger is a trigger script materialized from the default
// branch's tree. RepoRoot is the checkout it acts on. ConfigPath is the
// materialized .nightgauge/config.yaml and Ref the commit both were read from
// (#3965); the trigger reads its config, and run_script its targets, from
// them. Close removes the materialized files; it is safe on a nil receiver.
type automationTrigger struct {
	Script     string
	RepoRoot   string
	ConfigPath string
	Ref        string
	dir        string
}

// Close removes the materialized files.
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
// Trust (#3966, #3965): the trigger, dispatch and handler scripts, the
// .nightgauge/config.yaml that names the triggers, and (through Ref) the
// run_script targets are all read from one origin/<default> commit, never from
// the checked-out branch or working tree, so a branch cannot change what runs
// with the operator's credentials. A missing origin/<default> ref skips with a
// warning; a default branch without the trigger script or without the config
// has no automations and skips silently. A package var so tests can
// substitute it.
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
	var git gitRunner = func(stdin io.Reader, args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", top}, args...)...)
		cmd.Stdin = stdin
		var errOut bytes.Buffer
		cmd.Stderr = &errOut
		out, err := cmd.Output()
		if err != nil {
			// git's own reason, not just its exit status (#3966).
			if msg := strings.TrimSpace(errOut.String()); msg != "" {
				return out, fmt.Errorf("git %s: %w: %s", args[0], err, msg)
			}
			return out, fmt.Errorf("git %s: %w", args[0], err)
		}
		return out, nil
	}
	def := execution.DetectDefaultBranch(top)
	ref := "refs/remotes/origin/" + def
	// Pin the ref to one commit, so the listing, the read and run_script's
	// targets all come from the same tree even if origin/<default> moves.
	shaOut, err := git(nil, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	if err != nil {
		// `rev-parse --verify --quiet` exits 1 for a ref that does not exist;
		// any other failure is git itself failing and is reported as such.
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			fmt.Fprintf(stderr,
				"warning: automation trigger not run: origin/%s is not available locally; "+
					"the trigger runs only from the default branch's tree\n", def)
		} else {
			fmt.Fprintf(stderr,
				"warning: automation trigger not run: resolve origin/%s: %v\n", def, err)
		}
		return nil
	}
	sha := strings.TrimSpace(string(shaOut))
	entries, err := listAutomationFiles(git, sha)
	if err != nil {
		fmt.Fprintf(stderr,
			"warning: automation trigger not run: list scripts on origin/%s: %v\n", def, err)
		return nil
	}
	listed := func(rel string) bool {
		return slices.ContainsFunc(entries, func(e treeEntry) bool { return e.path == rel })
	}
	if !listed(automationTriggerRelPath) || !listed(automationConfigRelPath) {
		return nil // no automations on the default branch
	}
	dir, err := os.MkdirTemp("", "nightgauge-automation-")
	if err != nil {
		fmt.Fprintf(stderr, "warning: automation trigger not run: %v\n", err)
		return nil
	}
	trigger := &automationTrigger{
		Script:     filepath.Join(dir, filepath.FromSlash(automationTriggerRelPath)),
		RepoRoot:   top,
		ConfigPath: filepath.Join(dir, filepath.FromSlash(automationConfigRelPath)),
		Ref:        sha,
		dir:        dir,
	}
	// A missing dispatcher is not listed and so not written: the trigger
	// reports it itself.
	if err := materializeBlobs(git, entries, dir); err != nil {
		fmt.Fprintf(stderr,
			"warning: automation trigger not run: read scripts from origin/%s: %v\n", def, err)
		trigger.Close()
		return nil
	}
	return trigger
}

// gitRunner runs git in the checkout with the given stdin (nil for none); a
// failure carries git's stderr.
type gitRunner func(stdin io.Reader, args ...string) ([]byte, error)

// Git tree-entry values a materialized script must carry: a regular blob.
const (
	gitObjectBlob     = "blob"
	gitModeRegular    = "100644"
	gitModeExecutable = "100755"
)

// treeEntry is one record of `git ls-tree -z`.
type treeEntry struct {
	mode, kind, oid, path string
}

// listAutomationFiles lists the config and the trigger, dispatch and handler
// scripts in ref's tree with one NUL-separated `ls-tree`, so a path with a newline or
// space survives intact. Presence is read from the listing, never inferred
// from a git error. A non-regular entry (a symlink or submodule) or a path
// outside the requested pathspecs is refused: the whole trigger is not run.
func listAutomationFiles(git gitRunner, ref string) ([]treeEntry, error) {
	out, err := git(nil, "ls-tree", "-r", "-z", ref, "--",
		automationConfigRelPath, automationTriggerRelPath, automationDispatchRelPath,
		automationHandlersRelDir)
	if err != nil {
		return nil, err
	}
	var entries []treeEntry
	for _, rec := range strings.Split(string(out), "\x00") {
		if rec == "" {
			continue
		}
		meta, name, ok := strings.Cut(rec, "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) != 3 {
			return nil, fmt.Errorf("unexpected ls-tree record %q", rec)
		}
		e := treeEntry{mode: fields[0], kind: fields[1], oid: fields[2], path: name}
		if e.kind != gitObjectBlob || (e.mode != gitModeRegular && e.mode != gitModeExecutable) {
			return nil, fmt.Errorf("%q is not a regular file (mode %s, %s)", e.path, e.mode, e.kind)
		}
		if !isAutomationTreePath(e.path) {
			return nil, fmt.Errorf("%q is outside the automation scripts", e.path)
		}
		entries = append(entries, e)
	}
	return entries, nil
}

// isAutomationTreePath reports whether rel is one of the listed pathspecs
// and stays inside the materialization directory once joined to it.
func isAutomationTreePath(rel string) bool {
	// A path with "." or ".." elements could match the prefix yet name another
	// file once cleaned, so only an already clean, local path is accepted.
	if path.Clean(rel) != rel || !filepath.IsLocal(filepath.FromSlash(rel)) {
		return false
	}
	return rel == automationConfigRelPath || rel == automationTriggerRelPath ||
		rel == automationDispatchRelPath ||
		strings.HasPrefix(rel, automationHandlersRelDir+"/")
}

// materializeBlobs reads every entry's blob with one `git cat-file --batch`
// and writes it under dir as an executable file. A missing object or a short
// read is an error: a partial script never runs.
func materializeBlobs(git gitRunner, entries []treeEntry, dir string) error {
	var oids strings.Builder
	for _, e := range entries {
		oids.WriteString(e.oid + "\n")
	}
	out, err := git(strings.NewReader(oids.String()), "cat-file", "--batch")
	if err != nil {
		return err
	}
	r := bufio.NewReader(bytes.NewReader(out))
	for _, e := range entries {
		header, err := r.ReadString('\n')
		if err != nil {
			return fmt.Errorf("%s: truncated cat-file output", e.path)
		}
		fields := strings.Fields(header)
		if len(fields) != 3 || fields[0] != e.oid || fields[1] != gitObjectBlob {
			return fmt.Errorf("%s: cat-file replied %q", e.path, strings.TrimSpace(header))
		}
		size, err := strconv.Atoi(fields[2])
		if err != nil || size < 0 {
			return fmt.Errorf("%s: cat-file replied %q", e.path, strings.TrimSpace(header))
		}
		data := make([]byte, size+1) // content plus the trailing newline
		if _, err := io.ReadFull(r, data); err != nil || data[size] != '\n' {
			return fmt.Errorf("%s: truncated cat-file output", e.path)
		}
		dst := filepath.Join(dir, filepath.FromSlash(e.path))
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(dst, data[:size], 0o700); err != nil {
			return err
		}
	}
	return nil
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
	// The trigger reads this config, and run-script.sh its targets from this
	// commit, instead of the working tree (#3965).
	if trigger.ConfigPath != "" {
		env = append(env, "NIGHTGAUGE_AUTOMATION_CONFIG="+trigger.ConfigPath)
	}
	if trigger.Ref != "" {
		env = append(env, "NIGHTGAUGE_AUTOMATION_REF="+trigger.Ref)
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
