package stages

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
)

// The index lock wait (#4345): indexLockWait is shared by every command of one
// refresh. Variables so tests can shorten them.
var (
	indexLockWait = 10 * time.Second
	indexLockPoll = 200 * time.Millisecond
)

// indexLockHeldLine is the line git prints when the index lock exists. Anchored
// to the start of a line: merge output also carries file names, and a file can
// be called anything.
var indexLockHeldLine = regexp.MustCompile(`(?m)^(?:error|fatal): Unable to create '.*index\.lock': File exists`)

// What git releases that do not name the lock print for a blocked autostash or
// stash push. Other index failures print them too.
const (
	cannotAutostash  = "Cannot autostash"
	cannotWriteIndex = "could not write index"
)

// mergeAutostashRef holds the uncommitted edits of a merge in progress, or of a
// fast-forward that was killed.
const mergeAutostashRef = "MERGE_AUTOSTASH"

// indexLockSleep waits d, or less when ctx ends first. A seam for tests.
var indexLockSleep = func(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// indexLockGit runs the index-writing git commands. A seam for tests.
var indexLockGit = gitCombined

// ErrHalfUpdated matches a refresh error about a half-updated worktree: a merge
// an earlier run left open with unmerged paths or autostashed edits, edits a
// killed fast-forward left in MERGE_AUTOSTASH, or uncommitted edits not known to
// be in place.
var ErrHalfUpdated = errors.New("the worktree is half updated onto its base")

// indexLockError reports an index.lock another git process kept past the wait.
type indexLockError struct {
	path   string
	detail string
	// cause is the context error when a cancellation cut the wait short.
	cause error
	// treeChanged makes the error match ErrHalfUpdated.
	treeChanged bool
}

func (e *indexLockError) Unwrap() error { return e.cause }

func (e *indexLockError) Is(target error) bool { return e.treeChanged && target == ErrHalfUpdated }

func (e *indexLockError) Error() string {
	msg := fmt.Sprintf("another git process holds the index lock %s", e.path)
	if e.detail != "" {
		msg += "; " + e.detail
	}
	if e.cause != nil {
		msg += "; stopped waiting: " + e.cause.Error()
	}
	return msg
}

// HalfUpdatedStopReason is the stop reason for an ErrHalfUpdated refresh error, or
// "" for any other, after which the run may go on unless its context has ended.
// It carries [environment-halt], not [merge-conflict]: nothing conflicts, and
// an operator has to finish or undo the merge, or restore the edits.
func HalfUpdatedStopReason(err error) string {
	if !errors.Is(err, ErrHalfUpdated) {
		return ""
	}
	return fmt.Sprintf("[environment-halt] resumed worktree cannot be used as it is: %v", err)
}

func isLockError(err error) bool {
	var lockErr *indexLockError
	return errors.As(err, &lockErr)
}

// indexLock runs one refresh's index-writing git commands, waiting for a held
// index.lock. It never removes the lock file: the holder may still be writing.
type indexLock struct {
	workdir string
	// path is the absolute lock path. A linked worktree's is not under its
	// own .git, which is a file.
	path string
	// left is the wait the commands still share.
	left time.Duration
}

func newIndexLock(ctx context.Context, workdir string) (*indexLock, error) {
	path, err := gitOutput(ctx, workdir, "rev-parse", "--path-format=absolute", "--git-path", "index.lock")
	if err != nil {
		return nil, fmt.Errorf("locate the index lock: %w", err)
	}
	return &indexLock{workdir: workdir, path: path, left: indexLockWait}, nil
}

func (l *indexLock) held(detail string, cause error) error {
	return &indexLockError{path: l.path, detail: detail, cause: cause}
}

// heldChanged is held for a worktree that is not as the refresh found it.
func (l *indexLock) heldChanged(detail string) error {
	return &indexLockError{path: l.path, detail: detail, treeChanged: true}
}

func (l *indexLock) exists() bool {
	_, err := os.Lstat(l.path)
	return err == nil
}

// run runs git, again after each wait while the index lock blocks it. check,
// when set, runs after every blocked attempt and returns the error to stop with
// when a repeat is not safe. A lock
// that outlasts the wait is an indexLockError; any other failure is returned as
// git reported it, at the first attempt.
func (l *indexLock) run(ctx context.Context, check func(out string) error, args ...string) (string, error) {
	for {
		out, err := indexLockGit(ctx, l.workdir, args...)
		if err == nil {
			return out, nil
		}
		blocked, certain := l.blocked(ctx, out)
		if !blocked {
			return out, err
		}
		if check != nil {
			if checkErr := check(out); checkErr != nil {
				return out, checkErr
			}
		}
		waited, waitErr := l.wait(ctx)
		if waited {
			continue
		}
		if certain || waitErr != nil {
			return out, l.held("", waitErr)
		}
		return out, err
	}
}

// wait polls until the lock file is gone, for at least one interval, and
// reports whether to try again. It returns false once the shared wait is spent,
// or with the context's error when ctx ends first.
func (l *indexLock) wait(ctx context.Context) (bool, error) {
	for l.left >= indexLockPoll {
		l.left -= indexLockPoll
		if err := indexLockSleep(ctx, indexLockPoll); err != nil {
			return false, err
		}
		if !l.exists() {
			return true, nil
		}
	}
	return false, nil
}

// blocked reports whether a failed command was stopped by the index lock, and
// whether that is certain. Current git names the lock file; older releases
// print only the two messages below for an autostash or a stash push, so the
// lock file itself is checked too. With one of those messages and no lock file
// the lock may just have been released: worth another attempt, but not proof.
// Unmerged paths without git naming the lock are a real conflict.
func (l *indexLock) blocked(ctx context.Context, out string) (blocked, certain bool) {
	if indexLockHeldLine.MatchString(out) {
		return true, true
	}
	if conflicts, err := unmergedPaths(ctx, l.workdir); err != nil || len(conflicts) > 0 {
		return false, false
	}
	if l.exists() {
		return true, true
	}
	return strings.Contains(out, cannotAutostash) || strings.Contains(out, cannotWriteIndex), false
}

// treeCheckContext is for reading where the uncommitted work is after git was
// stopped. It outlives a cancellation of ctx: a killed check would report a
// half-updated tree or a conflict that nobody saw (#4375).
func treeCheckContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
}

// checkEdits confirms a blocked merge left the uncommitted work where it was.
// Otherwise a repeat could succeed without that work, so the returned error
// says where it is.
func (l *indexLock) checkEdits(ctx context.Context, before []string, out string) error {
	if autostashLeftover(out) != "" {
		return l.heldChanged("the uncommitted changes were left in a stash entry")
	}
	ctx, cancel := treeCheckContext(ctx)
	defer cancel()
	after, err := dirtyPaths(ctx, l.workdir)
	if err != nil {
		return l.heldChanged(fmt.Sprintf("cannot tell whether the uncommitted changes are intact: %v", err))
	}
	if slices.Equal(before, after) {
		return nil
	}
	if id := autostashID(ctx, l.workdir); id != "" {
		return l.heldChanged(autostashRecovery(id))
	}
	return l.heldChanged("the uncommitted changes are not as they were before the merge")
}

// autostashID is the commit holding a merge's autostashed edits, or "". The name
// also resolves to a tag or branch called MERGE_AUTOSTASH, which a fetch can bring
// in; git gives those a full name under refs/, and they are not an autostash.
func autostashID(ctx context.Context, workdir string) string {
	id, err := gitOutput(ctx, workdir, "rev-parse", "--verify", "--quiet", mergeAutostashRef)
	if err != nil {
		return ""
	}
	name, err := gitOutput(ctx, workdir, "rev-parse", "--symbolic-full-name", mergeAutostashRef)
	if err == nil && strings.HasPrefix(name, "refs/") {
		return ""
	}
	return id
}

// autostashRecovery says how to recover the edits in MERGE_AUTOSTASH when no
// merge is open. Applying them leaves the ref, which would stop the next refresh
// (#4382), so the advice clears it too, but only after the apply worked: a killed
// git leaves its index.lock, which stops the apply and not `git merge --quit`.
func autostashRecovery(id string) string {
	return fmt.Sprintf("the uncommitted changes are in %s; once no git process is using the worktree, "+
		"remove a leftover index.lock (`git rev-parse --git-path index.lock` prints its path) and "+
		"recover them with `git stash apply %s`; only after that succeeds, run `git merge --quit`, "+
		"which clears %s and keeps a copy in `git stash list`",
		mergeAutostashRef, id, mergeAutostashRef)
}

// leftoverAutostashError reports edits an earlier run's killed fast-forward left
// in MERGE_AUTOSTASH. A fast-forward writes no MERGE_HEAD, so there is no merge
// to abort (#4382).
func leftoverAutostashError(workdir, id string) error {
	return fmt.Errorf("%w: a merge that did not finish took the uncommitted changes out of %s; %s; "+
		"check `git status` for files the merge had already written",
		ErrHalfUpdated, workdir, autostashRecovery(id))
}

// cancelledMergeError is ctx's error after a cancellation killed an autostash
// merge that started with the uncommitted paths in before. A merge killed after
// it took those edits leaves them only in MERGE_AUTOSTASH, which `git stash list`
// does not show, so the error says how to recover them.
func cancelledMergeError(ctx context.Context, workdir string, before []string) error {
	if len(before) == 0 {
		return ctx.Err()
	}
	check, cancel := treeCheckContext(ctx)
	defer cancel()
	id := autostashID(check, workdir)
	if id == "" {
		return ctx.Err()
	}
	return fmt.Errorf("%s: %w", autostashRecovery(id), ctx.Err())
}

// checkReapplied looks at a merge that succeeded. git still
// succeeds, without naming the lock, when the lock kept it from reapplying the
// autostash. The base changed none of those files, and a reapply that really
// conflicts leaves unmerged paths, so without them this is no conflict.
func (l *indexLock) checkReapplied(ctx context.Context, out string) error {
	if autostashLeftover(out) == "" {
		return nil
	}
	ctx, cancel := treeCheckContext(ctx)
	defer cancel()
	if conflicts, err := unmergedPaths(ctx, l.workdir); err != nil || len(conflicts) > 0 {
		return nil
	}
	return fmt.Errorf("%w: the base was merged but git could not reapply the uncommitted changes, "+
		"probably because another git process held the index lock %s; "+
		"they are the newest \"autostash\" entry in `git stash list`", ErrHalfUpdated, l.path)
}
