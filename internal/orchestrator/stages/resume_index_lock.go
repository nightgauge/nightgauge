package stages

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
)

// The index lock wait (#4345): indexLockWait is shared by every command of one
// refresh, and indexLockAbortWait is kept for `git merge --abort`, which needs
// the same lock. Together they are the 10 s bound. Variables so tests can
// shorten them.
var (
	indexLockWait      = 8 * time.Second
	indexLockAbortWait = 2 * time.Second
	indexLockPoll      = 200 * time.Millisecond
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

// mergeAutostashRef holds the uncommitted edits of a merge in progress.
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

// ErrHalfUpdated matches a refresh error that left the worktree half updated: a
// merge still in progress, or uncommitted edits not known to be in place.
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
// "" for any other, after which the run may go on.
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
	// left is the wait the commands still share, abortLeft the abort's reserve.
	left, abortLeft time.Duration
}

func newIndexLock(ctx context.Context, workdir string) (*indexLock, error) {
	path, err := gitOutput(ctx, workdir, "rev-parse", "--path-format=absolute", "--git-path", "index.lock")
	if err != nil {
		return nil, fmt.Errorf("locate the index lock: %w", err)
	}
	return &indexLock{workdir: workdir, path: path, left: indexLockWait, abortLeft: indexLockAbortWait}, nil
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

// run runs git, again after each wait while the index lock blocks it. undo,
// when set, runs after every blocked attempt: it clears what the attempt left
// behind, or returns the error to stop with when a repeat is not safe. A lock
// that outlasts the wait is an indexLockError; any other failure is returned as
// git reported it, at the first attempt.
func (l *indexLock) run(ctx context.Context, undo func(out string) error, args ...string) (string, error) {
	return l.runWithin(ctx, []*time.Duration{&l.left}, undo, args...)
}

func (l *indexLock) runWithin(ctx context.Context, budgets []*time.Duration, undo func(out string) error, args ...string) (string, error) {
	for {
		out, err := indexLockGit(ctx, l.workdir, args...)
		if err == nil {
			return out, nil
		}
		blocked, certain := l.blocked(ctx, out)
		if !blocked {
			return out, err
		}
		if undo != nil {
			if undoErr := undo(out); undoErr != nil {
				return out, undoErr
			}
		}
		waited, waitErr := l.wait(ctx, budgets)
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
// reports whether to try again. It returns false once the budgets are spent, or
// with the context's error when ctx ends first.
func (l *indexLock) wait(ctx context.Context, budgets []*time.Duration) (bool, error) {
	for _, b := range budgets {
		for *b >= indexLockPoll {
			*b -= indexLockPoll
			if err := indexLockSleep(ctx, indexLockPoll); err != nil {
				return false, err
			}
			if !l.exists() {
				return true, nil
			}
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

// checkEdits confirms a blocked merge left the uncommitted work where it was.
// Otherwise a repeat could succeed without that work, so the returned error
// says where it is.
func (l *indexLock) checkEdits(ctx context.Context, before []string, out string) error {
	if autostashLeftover(out) != "" {
		return l.heldChanged("the uncommitted changes were left in a stash entry")
	}
	after, err := dirtyPaths(ctx, l.workdir)
	if err != nil {
		return l.heldChanged(fmt.Sprintf("cannot tell whether the uncommitted changes are intact: %v", err))
	}
	if slices.Equal(before, after) {
		return nil
	}
	if id := autostashID(ctx, l.workdir); id != "" {
		return l.heldChanged(fmt.Sprintf("the uncommitted changes are in %s; recover them with `git stash apply %s`", mergeAutostashRef, id))
	}
	return l.heldChanged("the uncommitted changes are not as they were before the merge")
}

// autostashID is the commit holding a merge's autostashed edits, or "".
func autostashID(ctx context.Context, workdir string) string {
	id, err := gitOutput(ctx, workdir, "rev-parse", "--verify", "--quiet", mergeAutostashRef)
	if err != nil {
		return ""
	}
	return id
}

// abortMerge aborts a merge in progress, waiting for the index lock with what
// is left of the shared wait and then the reserve. It runs even when ctx has
// ended, so a cancelled refresh leaves no merge behind.
//
// git drops MERGE_AUTOSTASH before it takes the index lock, so an abort the
// lock blocks forgets the uncommitted edits and the next one succeeds without
// them. The ref is put back after every failed attempt.
func (l *indexLock) abortMerge(ctx context.Context) error {
	ctx = context.WithoutCancel(ctx)
	if !mergeInProgress(ctx, l.workdir) {
		return nil
	}
	autostash := autostashID(ctx, l.workdir)
	restore := func(string) error {
		if autostash == "" {
			return nil
		}
		if out, err := gitCombined(ctx, l.workdir, "update-ref", mergeAutostashRef, autostash); err != nil {
			return fmt.Errorf("could not keep the uncommitted changes for the next abort (%s); recover them with `git stash apply %s`",
				firstLine(out), autostash)
		}
		return nil
	}
	out, err := l.runWithin(ctx, []*time.Duration{&l.left, &l.abortLeft}, restore, "merge", "--abort")
	if err == nil {
		return nil
	}
	if !isLockError(err) {
		err = fmt.Errorf("%w: %s", err, firstLine(out))
	}
	if restoreErr := restore(""); restoreErr != nil {
		err = fmt.Errorf("%w; %v", err, restoreErr)
	}
	return fmt.Errorf("the base merge is still in progress in %s: %w", l.workdir, err)
}

// checkReapplied looks at a merge or merge commit that succeeded. git still
// succeeds, without naming the lock, when the lock kept it from reapplying the
// autostash. The base changed none of those files, and a reapply that really
// conflicts leaves unmerged paths, so without them this is no conflict.
func (l *indexLock) checkReapplied(ctx context.Context, out string) error {
	if autostashLeftover(out) == "" {
		return nil
	}
	if conflicts, err := unmergedPaths(ctx, l.workdir); err != nil || len(conflicts) > 0 {
		return nil
	}
	return fmt.Errorf("%w: the base was merged but git could not reapply the uncommitted changes, "+
		"probably because another git process held the index lock %s; "+
		"they are the newest \"autostash\" entry in `git stash list`", ErrHalfUpdated, l.path)
}

// abortMergeOrLog aborts for a caller that stops the run whatever happens.
func (l *indexLock) abortMergeOrLog(ctx context.Context) {
	if err := l.abortMerge(ctx); err != nil {
		log.Printf("resume: could not abort the base merge: %v", err)
	}
}

// abortAfter aborts the merge a lock error interrupted. The returned error also
// says when the lock kept the merge from being aborted.
func (l *indexLock) abortAfter(ctx context.Context, lockErr error) error {
	if err := l.abortMerge(ctx); err != nil {
		var held *indexLockError
		if errors.As(lockErr, &held) {
			held.treeChanged = true
		}
		return fmt.Errorf("%w; %v", lockErr, err)
	}
	return lockErr
}
