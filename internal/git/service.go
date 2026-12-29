// Package git provides the pipeline's git operations on a checkout.
//
// Every operation runs the system git binary. The package used to read through
// go-git, which linked an SSH stack, an OpenPGP implementation and a second
// SHA-1 into the release CLI; #3192 measured that code as the bulk of what
// antivirus heuristics flagged on the Linux amd64 binary. git is a hard
// requirement of the pipeline anyway, so the reads now go through it too.
package git

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/nightgauge/nightgauge/internal/execution/codexprovision"
	"github.com/nightgauge/nightgauge/internal/issueslug"
	"github.com/nightgauge/nightgauge/internal/layout"
	"github.com/nightgauge/nightgauge/internal/reclaim"
)

// Service provides git operations on a repository.
type Service struct {
	repoPath string
}

// NewService opens the git repository whose root is repoPath.
//
// repoPath must BE the root of a working tree (or a bare repository), not a
// directory somewhere inside one, and that is load-bearing for write
// containment (docs/MULTI_REPO_WORKSPACE.md#write-containment-issue-129) — not
// a consequence of callers always passing a repository root, which they do not
// (openGitService passes os.Getwd(), getGitRoot passes "."). git itself walks
// up to the nearest enclosing repository, so a path that is NOT a repository
// would otherwise still open: a stale or ghost worktree directory such as
// `<repo>/.worktrees/issue-999`, left behind when a run's worktree was removed,
// resolves upward to the ENCLOSING primary checkout and every mutation aimed at
// the dead worktree lands in the operator's own tree instead. Opening a
// non-repository path must fail, not widen; the negative test in
// service_test.go pins that.
//
// Linked worktrees open normally: git resolves their common dir (objects,
// config, refs/remotes) itself.
func NewService(repoPath string) (*Service, error) {
	// git reports roots as absolute paths, and callers derive siblings from
	// Root() (filepath.Dir), so a relative path such as "." is made absolute.
	abs, err := filepath.Abs(repoPath)
	if err != nil {
		return nil, fmt.Errorf("open repo at %s: %w", repoPath, err)
	}
	s := &Service{repoPath: abs}
	if err := s.verifyRepositoryRoot(); err != nil {
		return nil, fmt.Errorf("open repo at %s: %w", repoPath, err)
	}
	return s, nil
}

// verifyRepositoryRoot fails unless repoPath is the root of a working tree or
// a bare repository. See NewService for why a parent walk must not succeed.
func (s *Service) verifyRepositoryRoot() error {
	fi, err := os.Stat(s.repoPath)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a directory", s.repoPath)
	}
	out, err := s.gitOutput("rev-parse", "--is-bare-repository", "--git-dir")
	if err != nil {
		return err
	}
	fields := strings.Split(strings.TrimSpace(out), "\n")
	if len(fields) != 2 {
		return fmt.Errorf("unexpected git rev-parse output %q", out)
	}
	if fields[0] == "true" {
		if fields[1] == "." {
			return nil
		}
		return fmt.Errorf("%s is inside the bare repository %s, not its root", s.repoPath, fields[1])
	}
	top, err := s.worktreeTopLevel()
	if err != nil {
		return err
	}
	if !sameDir(top, s.repoPath) {
		return fmt.Errorf("%s is not a repository root (the enclosing repository is %s)", s.repoPath, top)
	}
	return nil
}

// gitExec runs a git subcommand in this service's checkout and returns its
// combined output.
//
// Mutations use it, so a failure's message carries what git printed. git
// enforces the worktree safety guards an in-process implementation did not
// (#535): it refuses to check out a branch a sibling worktree holds, refuses to
// delete a branch another worktree sits on, and never moves HEAD before
// discovering the tree is dirty. Reads use gitOutput, which keeps stderr out of
// the parsed result.
func (s *Service) gitExec(args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = s.repoPath
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("git %s: %w: %s",
			strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// gitOutput runs a read-only git subcommand in this service's checkout and
// returns its standard output. Standard error is kept out of the result, so a
// warning git prints cannot corrupt the parse, and is quoted in the error.
func (s *Service) gitOutput(args ...string) (string, error) {
	return s.gitOutputEnv(context.Background(), nil, args...)
}

// gitOutputEnv is gitOutput with a context and with env added to the process
// environment.
func (s *Service) gitOutputEnv(ctx context.Context, env []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = s.repoPath
	cmd.Env = append(cmd.Environ(), env...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return string(out), fmt.Errorf("git %s: %w: %s",
			strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}

// refHash returns the commit a fully qualified ref (refs/heads/x,
// refs/remotes/origin/x) points at. found is false, with a nil error, when the
// ref does not exist; an error means git could not answer.
//
// for-each-ref rather than rev-parse or show-ref: rev-parse evaluates revision
// syntax, so a name such as "x~1" would resolve to a commit no ref is called,
// and show-ref exits 128 for both "absent" and "broken". for-each-ref matches
// by path prefix, so the exact-name comparison discards refs nested under the
// requested one.
func (s *Service) refHash(ref string) (hash string, found bool, err error) {
	out, err := s.gitOutput("for-each-ref", "--format=%(refname)%00%(objectname)", ref)
	if err != nil {
		return "", false, err
	}
	for _, line := range strings.Split(out, "\n") {
		name, obj, ok := strings.Cut(line, "\x00")
		if ok && name == ref {
			return obj, true, nil
		}
	}
	return "", false, nil
}

// headHash returns the commit HEAD points at.
func (s *Service) headHash() (string, error) {
	out, err := s.gitOutput("rev-parse", "--verify", "HEAD")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// validateRefArg rejects a ref name that git's own argument parser would read as
// an option rather than as a name.
//
// Building an argv for the git CLI creates this boundary: `git checkout <name>` and
// `git branch -D <name>` take the name as a positional operand, so a name
// beginning with "-" is smuggled in as a flag. Nothing legitimate is lost by
// refusing them — git itself will not create or resolve a branch whose name
// starts with "-" (`git check-ref-format --branch` rejects it).
//
// Branch names here are derived from issue titles, which on a public repository
// are supplied by anyone who can open an issue, so this is a real input boundary
// and not a defensive formality.
func validateRefArg(kind, name string) error {
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("%s name is empty", kind)
	}
	if strings.HasPrefix(name, "-") {
		return fmt.Errorf("refusing %s name %q: a leading %q makes git parse it as an option, not a name",
			kind, name, "-")
	}
	return nil
}

// BranchInfo holds information about the current branch.
type BranchInfo struct {
	Name   string `json:"name"`
	Hash   string `json:"hash"`
	IsHead bool   `json:"isHead"`
}

// CurrentBranch returns the name of the current branch.
func (s *Service) CurrentBranch() (string, error) {
	branch, err := s.currentBranchName()
	if err != nil {
		return "", fmt.Errorf("get HEAD: %w", err)
	}
	if branch != "" {
		return branch, nil
	}
	hash, err := s.headHash()
	if err != nil {
		return "", fmt.Errorf("get HEAD: %w", err)
	}
	return "", fmt.Errorf("HEAD is detached at %s", hash[:8])
}

// BranchCreate creates a new branch from current HEAD and checks it out.
//
// `git checkout -b`, for the atomicity reason spelled out on BranchCreateFrom.
func (s *Service) BranchCreate(name string) error {
	if err := validateRefArg("branch", name); err != nil {
		return err
	}
	if _, err := s.gitExec("checkout", "-b", name); err != nil {
		return fmt.Errorf("create branch %s: %w", name, err)
	}
	return nil
}

// BranchCreateFrom creates a new branch from the specified base branch and checks it out.
//
// The base is resolved here (local branch first, then origin/<base>) and the
// resulting commit is handed to `git checkout -B`, which is atomic: git stages
// the working-tree update first and only writes the branch ref and HEAD once it
// succeeds. The go-git checkout this replaced was not. In a linked worktree
// holding ANY modified tracked file — the normal state by the time a stage
// runs, since the extension runs `npm install` and codegen over tracked files
// before dispatch — it moved HEAD and created refs/heads/<name> in the COMMON
// store, then failed the reset that rejects a dirty tree. The caller saw only a
// failure, while the worktree was left on a branch that half-existed and every
// retry took the "branch already exists" path and failed identically forever
// (#535). git checks out a
// dirty tree the way `git checkout -B` always has: modifications that do not
// collide with the target are carried across and preserved.
func (s *Service) BranchCreateFrom(name, base string) error {
	if err := validateRefArg("branch", name); err != nil {
		return err
	}
	baseHash, err := s.resolveBranchHash(base)
	if err != nil {
		return fmt.Errorf("resolve base branch %s: %w", base, err)
	}

	if _, err := s.gitExec("checkout", "-B", name, baseHash); err != nil {
		return fmt.Errorf("create branch %s from %s: %w", name, base, err)
	}

	return nil
}

// LocalBranchExists reports whether the named local branch exists.
func (s *Service) LocalBranchExists(name string) (bool, error) {
	_, found, err := s.refHash("refs/heads/" + name)
	if err != nil {
		return false, fmt.Errorf("lookup local branch %s: %w", name, err)
	}
	return found, nil
}

// RemoteBranchExists reports whether the named remote branch exists on origin.
func (s *Service) RemoteBranchExists(name string) (bool, error) {
	branches, err := s.ListRemoteBranches()
	if err != nil {
		return false, err
	}
	for _, branch := range branches {
		if branch == name {
			return true, nil
		}
	}
	return false, nil
}

// ResetLocalBranchToRemote points the local branch ref at origin/<name>,
// creating it when absent and force-updating it when it already exists — e.g.
// a stale ref left by a prior pipeline run that has since diverged from the
// pushed tip. The caller must Fetch beforehand so refs/remotes/origin/<name>
// is current.
//
// This makes the remote authoritative on re-runs: the worktree starts from the
// already-pushed (and previously validated) commit, so later commits
// fast-forward and push cleanly. Without it, a stale diverged local branch is
// checked out as-is, the push is rejected as non-fast-forward, the force-push
// safety hook blocks the overwrite, and pr-create dead-ends with no PR.
//
// # Why this refuses a branch some worktree has checked out (#1499)
//
// `git update-ref` writes the ref (and its reflog entry) and NOTHING else — no
// index, no working tree. On a branch nobody has checked out that is exactly
// right. On a CHECKED-OUT branch
// it desynchronises HEAD from the tree that is sitting on it: every path the
// old and new commits differ in immediately reports as a staged change that no
// process wrote, because `git status` is relative to HEAD.
//
// Branch refs live in the repository's common dir, so the write lands in the
// SHARED ref store no matter which worktree the caller is in —
// the desynchronised checkout can be the primary one, belonging to the
// operator, in a repository this run has nothing to do with.
//
// That is the 2026-09-06 incident. `refs/heads/main` in the dashboard's main
// checkout moved to origin/main with an empty reflog message and an untouched
// tree; the 31-path delta then read as fresh dirt to every pipeline slot's
// worktree-containment baseline, and three concurrent slots in three OTHER
// repositories were each killed for a breach none of them committed.
//
// So: protected branches are refused outright, a branch another worktree holds
// is refused with *BranchHeldByWorktreeError and nothing is written, and when
// the caller's OWN checkout holds the branch the move goes through
// `git reset --hard`, which moves ref and tree together and writes a reflog
// entry. Occupancy is asked of `git worktree list`, which answers for the whole
// repository from any member — see branchesHeldByWorktrees.
func (s *Service) ResetLocalBranchToRemote(name string) error {
	if err := validateRefArg("branch", name); err != nil {
		return err
	}
	// A per-issue branch is the only thing this is for. `nightgauge git
	// branch-create main` reached here as an unvalidated positional argument
	// and is the one command that can force-move the default branch of
	// whatever checkout it is run from.
	if name == "main" || name == "master" {
		return fmt.Errorf("refusing to reset protected branch %q to origin/%s", name, name)
	}

	remoteHash, found, err := s.refHash("refs/remotes/origin/" + name)
	if err != nil {
		return fmt.Errorf("lookup remote branch origin/%s: %w", name, err)
	}
	if !found {
		return fmt.Errorf("lookup remote branch origin/%s: reference not found", name)
	}

	held, err := s.branchesHeldByWorktrees()
	if err != nil {
		// Occupancy unknown. Refusing is the safe read: the failure mode of
		// writing anyway is a silently corrupted checkout somewhere else.
		return fmt.Errorf("reset local branch %s: cannot determine worktree occupancy: %w", name, err)
	}
	if holder, occupied := held[name]; occupied {
		own, ownErr := s.worktreeTopLevel()
		if ownErr != nil || !sameDir(own, holder) {
			return &BranchHeldByWorktreeError{Branch: name, Worktree: holder}
		}
		// Our own checkout holds it, so we are entitled to move its tree —
		// and must, or the ref move leaves this tree reporting phantom dirt.
		if _, err := s.gitExec("reset", "--hard", "refs/remotes/origin/"+name); err != nil {
			return fmt.Errorf("reset local branch %s to origin/%s: %w", name, name, err)
		}
		return nil
	}

	if _, err := s.gitExec("update-ref", "-m", "nightgauge: reset "+name+" to origin/"+name,
		"refs/heads/"+name, remoteHash); err != nil {
		return fmt.Errorf("reset local branch %s to origin/%s: %w", name, name, err)
	}

	return nil
}

// worktreeTopLevel is the root of the working tree this service is operating
// in — what `git worktree list` names the caller's own entry.
func (s *Service) worktreeTopLevel() (string, error) {
	out, err := s.gitOutput("rev-parse", "--show-toplevel")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// sameDir compares two directory paths after resolving symlinks, because
// `git worktree list` reports the real path while a caller's CWD may reach the
// same directory through one (/tmp on macOS is the standing example).
func sameDir(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	ra, err := filepath.EvalSymlinks(a)
	if err != nil {
		ra = filepath.Clean(a)
	}
	rb, err := filepath.EvalSymlinks(b)
	if err != nil {
		rb = filepath.Clean(b)
	}
	return ra == rb
}

// ListLocalBranches returns all local branch names (excluding HEAD).
//
// The set is repository-wide, and that is deliberate (#541c). Since #540 taught
// the service to resolve the common git dir, a call from inside a linked
// worktree enumerates every branch in the repository rather than the one that
// worktree has checked out. `git branch --list` answers identically from the
// same place, so this is git's own semantics rather than an artefact of the
// port, and it is the set every caller wants: branch pickers, reconcile sweeps
// and diagnostics all ask about the repository, not about one checkout.
//
// #541 asked whether the branch-cleanup sweep should be handed a pre-narrowed
// list instead. It should not, and the reason is where the protection has to
// live. A filtered input cannot protect a branch a worktree claims AFTER the
// filter ran — that race is precisely the shape #541 was reported as — and a
// second definition of "deletable" sitting beside the code that actually
// deletes is free to drift from it. So occupancy is enforced at the point of
// deletion, where nothing can get past it:
//
//   - BranchCleanup refuses the entire operation — local half and remote half —
//     with *BranchHeldByWorktreeError whenever a worktree holds the branch, and
//     re-classifies git's own late refusal the same way.
//   - The `git branch-cleanup` sweep additionally tests occupancy per branch
//     before attempting a delete and reports "skipped" rather than "deleted".
//
// Branch SHAPE is filtered by the same callers, per branch, via
// IsCleanupCandidate — that is what excludes main, master, operator prefixes
// such as wip/, and anything without an issue number. Neither filter belongs
// here: narrowing this enumerator would make it answer a question its other
// callers never asked.
func (s *Service) ListLocalBranches() ([]string, error) {
	// %(refname), not %(refname:short): the short form disambiguates a branch
	// that shares a name with a tag as "heads/<name>".
	out, err := s.gitOutput("for-each-ref", "--format=%(refname)", "refs/heads")
	if err != nil {
		return nil, fmt.Errorf("list references: %w", err)
	}

	var branches []string
	for _, name := range strings.Split(out, "\n") {
		if strings.HasPrefix(name, "refs/heads/") {
			branches = append(branches, strings.TrimPrefix(name, "refs/heads/"))
		}
	}

	sort.Strings(branches)
	return branches, nil
}

// ListRemoteBranches returns all remote branch names (without the origin/ prefix).
// Uses git ls-remote, so the system's SSH agent and credential helpers apply.
func (s *Service) ListRemoteBranches() ([]string, error) {
	cmd := exec.Command("git", "ls-remote", "--heads", "origin")
	cmd.Dir = s.repoPath
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git ls-remote: %w", err)
	}

	var branches []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" {
			continue
		}
		parts := strings.Fields(line)
		if len(parts) < 2 {
			continue
		}
		ref := parts[1]
		// Strip refs/heads/ prefix
		name := strings.TrimPrefix(ref, "refs/heads/")
		branches = append(branches, name)
	}

	sort.Strings(branches)
	return branches, nil
}

// BranchDelete deletes a local branch.
//
// `git branch -D`, so a branch another worktree has checked out is refused
// ("cannot delete branch 'x' used by worktree at …") instead of orphaning that
// worktree on an unborn HEAD with its commits reachable only through the
// reflog. Removing the ref through go-git had no such guard, and with
// common-dir resolution the branch being removed is the SHARED one every
// sibling worktree points at. git also drops the branch.<name>.* config as part
// of the delete, so nothing here has to rewrite the config file — which is why
// the go-git SetConfig round-trip (and the operator comments it discards) is
// gone.
func (s *Service) BranchDelete(name string) error {
	if err := validateRefArg("branch", name); err != nil {
		return err
	}
	if _, err := s.gitExec("branch", "-D", name); err != nil {
		return fmt.Errorf("delete branch %s: %w", name, err)
	}

	return nil
}

// BranchDeleteRemote removes origin's copy of the branch. It reports
// alreadyAbsent=true when origin was confirmed not to carry the ref, so the
// caller can say which of "deleted" and "was already gone" happened.
//
// The push is a MUTATION and shells out, like PushBranch. It used to go through
// go-git with the *http.BasicAuth NewService built from GITHUB_TOKEN, which
// go-git rejects against an SSH remote with "invalid auth method" (#1921).
// That made the delete fail on every SSH checkout, whether or not the ref was
// there. git resolves credentials the way the machine already does (SSH agent,
// credential helper, insteadOf rewrites).
//
// "Already absent" is established by reading the remote (`git ls-remote`),
// never inferred from a failed push: a delete that fails while the ref is still
// there returns the push error as itself (auth, network, protection). An
// unreadable remote is not absence either. When ls-remote fails, the delete is
// attempted anyway, because "I could not ask" must never be recorded as "it is
// gone".
func (s *Service) BranchDeleteRemote(name string) (alreadyAbsent bool, err error) {
	if err := validateRefArg("branch", name); err != nil {
		return false, err
	}
	if exists, lsErr := s.RemoteBranchExists(name); lsErr == nil && !exists {
		return true, nil
	}

	_, pushErr := s.gitExec("push", "origin", ":refs/heads/"+name)
	if pushErr == nil {
		return false, nil
	}
	// A server-side delete (delete_branch_on_merge) can land between the check
	// and the push, making git report a missing ref. Absent after the attempt
	// is that race, confirmed by reading the remote rather than the message.
	if stillThere, lsErr := s.RemoteBranchExists(name); lsErr == nil && !stillThere {
		return true, nil
	}
	return false, fmt.Errorf("delete remote branch %s: %w", name, pushErr)
}

// ErrBranchHeldByWorktree is the sentinel behind BranchHeldByWorktreeError, so
// a caller that only needs the classification can use errors.Is without
// depending on the concrete type.
var ErrBranchHeldByWorktree = errors.New("branch is checked out by a worktree")

// BranchHeldByWorktreeError says a cleanup did nothing because a worktree still
// has the branch checked out — i.e. a run is live on it. It is the middle of
// BranchCleanup's three outcomes and exists so that outcome is distinguishable
// at the call site from both "the branch is gone" (nil) and "a half genuinely
// failed" (any other error).
//
// Occupancy is not the same kind of event as a failure: the branch is in active
// use, not stale, so a sweep should report it as skipped and come back later,
// while an ordinary error is something to surface. Collapsing the two is how
// #541 stayed invisible — the caller could not tell them apart, so it reported
// neither.
//
// Worktree is empty only when git refused the delete but the worktree listing
// could not name the holder (a listing that raced the delete, or an older git
// phrasing the refusal differently).
type BranchHeldByWorktreeError struct {
	Branch   string
	Worktree string
}

func (e *BranchHeldByWorktreeError) Error() string {
	if e.Worktree == "" {
		return fmt.Sprintf("branch %s is checked out by a worktree", e.Branch)
	}
	return fmt.Sprintf("branch %s is checked out by the worktree at %s", e.Branch, e.Worktree)
}

func (e *BranchHeldByWorktreeError) Unwrap() error { return ErrBranchHeldByWorktree }

// branchesHeldByWorktrees maps every branch some worktree of this repository
// currently has checked out to that worktree's path.
//
// `git worktree list` reports the whole set from any member of the repository,
// including the caller's own worktree and the primary checkout, which is what
// makes it usable as an occupancy oracle rather than a self-report. Detached
// worktrees contribute nothing: they emit `detached` instead of a `branch` line
// and hold no branch ref hostage.
//
// This shells out rather than reading <common>/worktrees/*/HEAD by hand because
// git owns that layout; a hand-rolled reader is a second, weaker copy of a rule
// git already enforces in `git branch -D` (see gitExec).
func (s *Service) branchesHeldByWorktrees() (map[string]string, error) {
	out, err := s.gitExec("worktree", "list", "--porcelain")
	if err != nil {
		return nil, fmt.Errorf("list worktrees: %w", err)
	}

	held := make(map[string]string)
	var current string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimRight(line, "\r")
		switch {
		case strings.HasPrefix(line, "worktree "):
			current = strings.TrimPrefix(line, "worktree ")
		case strings.HasPrefix(line, "branch refs/heads/"):
			held[strings.TrimPrefix(line, "branch refs/heads/")] = current
		}
	}
	return held, nil
}

// BranchCleanup removes a branch locally and on origin, idempotently.
//
// Three outcomes, three distinguishable returns (#541):
//
//   - nil — the branch is gone locally AND on origin. Already-absent counts:
//     the contract is the end state, not who produced it.
//   - *BranchHeldByWorktreeError — a worktree holds the branch, so NOTHING was
//     deleted. Both refs are exactly as they were.
//   - any other error — a half genuinely failed; the message names which.
//
// The old shape had two: it deleted the remote first, deleted the local second,
// and returned an error only when BOTH halves failed. So a live run's branch —
// local delete correctly refused by git, remote delete succeeding regardless —
// came back nil, and the run lost the pushed branch its PR is opened from and
// the branch a re-run's ResetLocalBranchToRemote fetches to recover state, while
// the caller was told it had cleaned up a stale branch.
//
// The remote half is CONDITIONAL on the local half having actually succeeded,
// not merely attempted, and the coupling is a value rather than statement order:
// deleteLocalBranch answers "is it gone", and the remote delete lives after an
// early return on false. Reordering the statements cannot reopen #541 — there is
// no order in which the remote delete runs before a function that has already
// returned. Order alone was never the bug; the missing dependency was.
func (s *Service) BranchCleanup(name string) error {
	if name == "main" || name == "master" {
		return fmt.Errorf("refusing to delete protected branch %q", name)
	}
	// Before either half, so an option-like name is refused before the local
	// delete rather than only when the remote half builds its argv.
	if err := validateRefArg("branch", name); err != nil {
		return err
	}

	localGone, err := s.deleteLocalBranch(name)
	if !localGone {
		if err == nil {
			// Defensive: deleteLocalBranch never returns (false, nil). If a
			// future edit makes it, refuse rather than fall through to the
			// remote on an unexplained refusal.
			err = fmt.Errorf("branch cleanup %s: local branch was not removed", name)
		}
		return err
	}

	if _, err := s.BranchDeleteRemote(name); err != nil {
		return fmt.Errorf("branch cleanup %s: remote: %w", name, err)
	}

	// Prune stale remote-tracking refs — best-effort bookkeeping, not part of
	// the outcome.
	_ = s.Fetch(true)

	return nil
}

// deleteLocalBranch reports whether refs/heads/<name> is gone once it returns.
//
// It returns (true, nil) when the branch was removed or was never there, and
// (false, err) with a non-nil err otherwise — never (false, nil), so a caller
// can gate destructive follow-up work on the bool alone.
func (s *Service) deleteLocalBranch(name string) (bool, error) {
	exists, err := s.LocalBranchExists(name)
	if err != nil {
		return false, fmt.Errorf("branch cleanup %s: local: %w", name, err)
	}
	if !exists {
		return true, nil
	}

	if delErr := s.BranchDelete(name); delErr != nil {
		return false, s.classifyLocalDeleteFailure(name, delErr)
	}

	// Re-read rather than trust the exit code. This whole issue is one caller
	// assuming a delete happened because it was attempted.
	stillThere, err := s.LocalBranchExists(name)
	if err != nil {
		return false, fmt.Errorf("branch cleanup %s: local: %w", name, err)
	}
	if stillThere {
		return false, fmt.Errorf(
			"branch cleanup %s: local: git reported success but refs/heads/%s still exists", name, name)
	}
	return true, nil
}

// classifyLocalDeleteFailure turns git's refusal into the outcome that describes
// it. The worktree listing is asked first because it names the holder; git's own
// message is the fallback for the case the listing cannot cover — a worktree
// added between the listing and the delete, or an older git that says "checked
// out at" instead of "used by worktree at".
func (s *Service) classifyLocalDeleteFailure(name string, delErr error) error {
	if held, err := s.branchesHeldByWorktrees(); err == nil {
		if path, occupied := held[name]; occupied {
			return &BranchHeldByWorktreeError{Branch: name, Worktree: path}
		}
	}

	refusal := strings.ToLower(delErr.Error())
	if strings.Contains(refusal, "used by worktree") || strings.Contains(refusal, "checked out at") {
		return &BranchHeldByWorktreeError{Branch: name}
	}

	return fmt.Errorf("branch cleanup %s: local: %w", name, delErr)
}

// FindEpicBranch searches remote branches for one matching the epic/<number>-* pattern.
//
// epicNumber is an issue number in this checkout's repository: epic/<N>-*
// here is the branch of this repository's #N. Run it only in the epic's own
// repository's checkout; a sub-issue of an epic elsewhere has no epic branch
// (EpicBranchParent, #2377).
func (s *Service) FindEpicBranch(epicNumber int) (string, error) {
	branches, err := s.ListRemoteBranches()
	if err != nil {
		return "", err
	}

	prefix := fmt.Sprintf("epic/%d-", epicNumber)
	for _, b := range branches {
		if strings.HasPrefix(b, prefix) {
			return b, nil
		}
	}

	return "", fmt.Errorf("no epic branch found matching epic/%d-*", epicNumber)
}

// Checkout switches to the specified branch.
//
// Through git, so the worktree-occupancy guard applies: a branch another linked
// worktree already has checked out is refused, naming the holding worktree.
// The go-git checkout this replaced had no such check — it never read
// <common>/worktrees/*/HEAD — so it put two worktrees on one branch, and that is
// silent data loss rather
// than an oddity: the second stage's `git add -A && git commit` (commitAll)
// sees the first stage's files as deletions and erases its deliverable from the
// branch tip. The re-run paths of `nightgauge git branch-create` (the
// remoteExists and localExists cases) reach this on every retry.
func (s *Service) Checkout(branch string) error {
	if err := validateRefArg("branch", branch); err != nil {
		return err
	}
	if _, err := s.gitExec("checkout", branch); err != nil {
		return fmt.Errorf("checkout %s: %w", branch, err)
	}

	return nil
}

// DefaultBranch returns the repository default branch, preferring origin/HEAD when available.
func (s *Service) DefaultBranch() (string, error) {
	// -q: exit 1 with no output when origin/HEAD is absent or not symbolic.
	if out, err := s.gitOutput("symbolic-ref", "-q", "refs/remotes/origin/HEAD"); err == nil {
		target := strings.TrimPrefix(strings.TrimSpace(out), "refs/remotes/origin/")
		if target != "" {
			return target, nil
		}
	}

	for _, candidate := range []string{"main", "master"} {
		if _, found, err := s.refHash("refs/remotes/origin/" + candidate); err == nil && found {
			return candidate, nil
		}
		if _, found, err := s.refHash("refs/heads/" + candidate); err == nil && found {
			return candidate, nil
		}
	}

	return "", fmt.Errorf("cannot determine default branch: no origin/HEAD, main, or master ref found")
}

// Fetch fetches from origin, pruning remote-tracking branches origin no
// longer carries when prune is set.
//
// It goes through git, which resolves credentials the way the machine already
// does: SSH agent, GIT_SSH_COMMAND, insteadOf rewrites and ~/.ssh/config
// (#2081). The prune refspec is explicit,
// so nothing depends on the remote's configured fetch refspec.
func (s *Service) Fetch(prune bool) error {
	args := []string{"fetch", "origin"}
	if prune {
		args = []string{"fetch", "--prune", "origin", "+refs/heads/*:refs/remotes/origin/*"}
	}
	if _, err := s.gitExec(args...); err != nil {
		return fmt.Errorf("fetch: %w", err)
	}
	return nil
}

// Push pushes the current branch to origin, through PushBranch and so through
// the git CLI.
//
// git runs the repository's pre-push hook, the publication guard (#2365)
// included, and the refspec names only the current branch.
func (s *Service) Push() error {
	branch, err := s.CurrentBranch()
	if err != nil {
		return fmt.Errorf("push: %w", err)
	}
	return s.PushBranch(branch)
}

// PushBranch publishes a local branch to origin.
//
// git resolves credentials the way the user's machine already does — SSH
// agent, credential helper, insteadOf rewrites — all of which a user has
// necessarily configured, because they cloned the repository (#593, #878).
//
// The refspec is explicit, so nothing here depends on push.default.
// "Everything up-to-date" exits 0.
func (s *Service) PushBranch(name string) error {
	// Building an argv makes the ref name an operand, so a leading "-" would be
	// parsed as a flag.
	if err := validateRefArg("branch", name); err != nil {
		return err
	}
	refSpec := fmt.Sprintf("refs/heads/%s:refs/heads/%s", name, name)
	if _, err := s.gitExec("push", "origin", refSpec); err != nil {
		return fmt.Errorf("push branch %s: %w", name, err)
	}
	return nil
}

// StatusResult holds working tree status.
type StatusResult struct {
	IsClean        bool         `json:"isClean"`
	StagedFiles    []FileChange `json:"stagedFiles,omitempty"`
	UnstagedFiles  []FileChange `json:"unstagedFiles,omitempty"`
	UntrackedFiles []string     `json:"untrackedFiles,omitempty"`
}

// FileChange represents a file change in the working tree.
type FileChange struct {
	Path   string `json:"path"`
	Status string `json:"status"` // "modified", "added", "deleted", "renamed"
}

// Status returns the working tree status.
func (s *Service) Status() (*StatusResult, error) {
	entries, err := s.porcelainStatus()
	if err != nil {
		return nil, fmt.Errorf("get status: %w", err)
	}

	result := &StatusResult{IsClean: len(entries) == 0}
	for _, e := range entries {
		switch {
		case e.staging == '?':
			result.UntrackedFiles = append(result.UntrackedFiles, e.path)
		case e.staging != ' ':
			result.StagedFiles = append(result.StagedFiles, FileChange{
				Path:   e.path,
				Status: statusCode(e.staging),
			})
		}
		if e.worktree != ' ' && e.worktree != '?' {
			result.UnstagedFiles = append(result.UnstagedFiles, FileChange{
				Path:   e.path,
				Status: statusCode(e.worktree),
			})
		}
	}

	sort.Strings(result.UntrackedFiles)
	sort.Slice(result.StagedFiles, func(i, j int) bool { return result.StagedFiles[i].Path < result.StagedFiles[j].Path })
	sort.Slice(result.UnstagedFiles, func(i, j int) bool { return result.UnstagedFiles[i].Path < result.UnstagedFiles[j].Path })

	return result, nil
}

// statusEntry is one path from `git status --porcelain=v1`: the index (X) and
// working-tree (Y) status letters and the path.
type statusEntry struct {
	staging  byte
	worktree byte
	path     string
}

// porcelainStatus lists every changed and untracked path. Untracked files are
// listed one by one (--untracked-files=all), not collapsed to their directory,
// and ignored files are not listed.
func (s *Service) porcelainStatus() ([]statusEntry, error) {
	out, err := s.gitOutput("status", "--porcelain=v1", "-z", "--untracked-files=all")
	if err != nil {
		return nil, err
	}
	return parsePorcelainStatus(out), nil
}

// parsePorcelainStatus parses `git status --porcelain=v1 -z` output. Each
// record is "XY <path>" terminated by NUL; a rename or copy is followed by one
// more NUL-terminated field, the source path, which is skipped.
func parsePorcelainStatus(out string) []statusEntry {
	var entries []statusEntry
	fields := strings.Split(out, "\x00")
	for i := 0; i < len(fields); i++ {
		f := fields[i]
		if len(f) < 4 {
			continue
		}
		e := statusEntry{staging: f[0], worktree: f[1], path: f[3:]}
		entries = append(entries, e)
		if e.staging == 'R' || e.staging == 'C' || e.worktree == 'R' || e.worktree == 'C' {
			i++
		}
	}
	return entries
}

// commitSignature is the identity a commit made by the service records.
type commitSignature struct {
	Name  string
	Email string
	When  time.Time
}

// pipelineSignature is the author of commits the service makes. When the
// binary exported a GitHub App's bot identity (GIT_AUTHOR_NAME/EMAIL, #1955)
// the commit is the App's, matching what git subprocesses record; otherwise
// it is the generic pipeline identity.
func pipelineSignature(when time.Time) *commitSignature {
	name, email := os.Getenv("GIT_AUTHOR_NAME"), os.Getenv("GIT_AUTHOR_EMAIL")
	if name == "" || email == "" {
		name, email = "Nightgauge Pipeline", "pipeline@nightgauge.dev"
	}
	return &commitSignature{Name: name, Email: email, When: when}
}

// Commit stages all changes and creates a commit, authored and committed by
// pipelineSignature.
func (s *Service) Commit(message string) (string, error) {
	if _, err := s.gitExec("add", "-A"); err != nil {
		return "", fmt.Errorf("stage changes: %w", err)
	}

	sig := pipelineSignature(time.Now())
	date := sig.When.Format(time.RFC3339)
	cmd := exec.Command("git", "commit", "-q", "-m", message)
	cmd.Dir = s.repoPath
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME="+sig.Name, "GIT_AUTHOR_EMAIL="+sig.Email, "GIT_AUTHOR_DATE="+date,
		"GIT_COMMITTER_NAME="+sig.Name, "GIT_COMMITTER_EMAIL="+sig.Email, "GIT_COMMITTER_DATE="+date,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("commit: %w: %s", err, strings.TrimSpace(string(out)))
	}

	hash, err := s.headHash()
	if err != nil {
		return "", fmt.Errorf("commit: read new HEAD: %w", err)
	}
	return hash, nil
}

// LogEntry represents a single commit log entry.
type LogEntry struct {
	Hash    string `json:"hash"`
	Message string `json:"message"`
	Author  string `json:"author"`
	Date    string `json:"date"`
}

// Log returns recent commit entries.
func (s *Service) Log(limit int) ([]LogEntry, error) {
	if limit <= 0 {
		limit = 10
	}

	// %x1f separates fields; %s is the subject, which holds no newline.
	out, err := s.gitOutput("log", fmt.Sprintf("-n%d", limit), "--format=%H%x1f%an%x1f%aI%x1f%s")
	if err != nil {
		return nil, fmt.Errorf("get log: %w", err)
	}

	var entries []LogEntry
	for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		parts := strings.SplitN(line, "\x1f", 4)
		if len(parts) != 4 || len(parts[0]) < 8 {
			continue
		}
		date := parts[2]
		if when, perr := time.Parse(time.RFC3339, parts[2]); perr == nil {
			date = when.Format("2006-01-02 15:04")
		}
		entries = append(entries, LogEntry{
			Hash:    parts[0][:8],
			Message: parts[3],
			Author:  parts[1],
			Date:    date,
		})
	}

	return entries, nil
}

// Diff returns the diff of unstaged changes.
func (s *Service) Diff() (string, error) {
	entries, err := s.porcelainStatus()
	if err != nil {
		return "", fmt.Errorf("get status: %w", err)
	}

	var diffParts []string
	for _, e := range entries {
		if e.worktree != ' ' && e.worktree != '?' {
			diffParts = append(diffParts, fmt.Sprintf("--- %s [%s]", e.path, statusCode(e.worktree)))
		}
	}

	sort.Strings(diffParts)
	if len(diffParts) == 0 {
		return "No changes.", nil
	}

	return strings.Join(diffParts, "\n"), nil
}

// AbortPipeline cleans up a pipeline branch: checks out main and deletes the feature branch.
//
// The delete goes through BranchDelete rather than a second inline copy of it,
// so the worktree-occupancy guard covers this path too: aborting one run must
// never yank the branch out from under a concurrent run's worktree.
func (s *Service) AbortPipeline(featureBranch string) error {
	// Checkout main first
	if err := s.Checkout("main"); err != nil {
		return fmt.Errorf("checkout main: %w", err)
	}

	return s.BranchDelete(featureBranch)
}

// ResetPipeline resets the working tree to a clean state (hard reset to HEAD).
//
// Before resetting, it preserves any unlanded deliverable a pipeline stage
// recorded: if dev-{N}.json in the clone's pipeline state directory lists
// created/modified files that are still present on disk and uncommitted, those
// changes are committed to the current branch as a recovery commit FIRST, so
// the reset below cannot discard them. A hard reset+clean called on a
// worktree holding a completed-but-uncommitted implementation is exactly the
// destroy-on-revert mechanism from Issue #289. Any baseline stash this branch
// is carrying (`<stage>-<issue>-baseline`, taken by the CI-gate
// baseline-failure detector) is also popped first so it is never silently
// left behind.
//
// The deliverable guard answers in three states, not two (#297). "There is
// nothing to preserve" and "I could not tell what this tree holds" used to
// share one `return nil` and therefore one consequence — reset anyway — so
// every input the guard failed to understand read as permission to destroy: a
// detached HEAD (which is how every pipeline worktree starts), a stray
// `temp-pre-push-<n>` branch, a handoff path resolved against the wrong root,
// a handoff written in a shape the struct did not model. An UNDETERMINED
// verdict now commits the whole tree as a checkpoint instead, and if even that
// fails ResetPipeline refuses to run rather than falling through to the
// destructive path.
//
// Both rescue commits are scanned with gitleaks first (#4434). A finding, or a
// scan that cannot run, refuses the reset and leaves the work staged. When
// gitleaks is not installed the commit is made and the log says so.
func (s *Service) ResetPipeline() error {
	verdict, err := s.preserveUnlandedDeliverable()
	if errors.Is(err, errCommitRefused) {
		// The checkpoint would scan the same tree and be refused again.
		return fmt.Errorf("refusing to hard-reset %s: %w", s.repoPath, err)
	}
	if err != nil {
		log.Printf("git: ResetPipeline: could not establish what the working tree holds: %v", err)
	}
	if verdict == preserveUndetermined {
		// Fail toward keeping the work. A checkpoint commit costs an operator
		// one `git reset HEAD~1`; the alternative cost #289 a completed
		// implementation and $14.84 of the run that produced it.
		if cerr := s.checkpointUncommitted(); cerr != nil {
			return fmt.Errorf("refusing to hard-reset %s: the working tree may hold unlanded pipeline "+
				"work and the safety checkpoint failed: %w", s.repoPath, cerr)
		}
	}
	if err := s.reclaimPipelineStashes(); err != nil {
		log.Printf("git: ResetPipeline: failed to reclaim pipeline stashes: %v", err)
	}

	head, err := s.headHash()
	if err != nil {
		return fmt.Errorf("get HEAD: %w", err)
	}

	// Reset and clean through git, because "untracked" and "IGNORED" are
	// different sets and only git knows the difference. The go-git reset and
	// clean this replaced honoured neither .gitignore nor .git/info/exclude, so
	// both wiped node_modules/, build caches and environment files along with
	// the junk. `git reset --hard`
	// touches tracked content only and `git clean -fd` removes exactly what the
	// reset is for — untracked files and directories — leaving ignored paths
	// alone. Adding -x to the clean would restore the bug.
	if _, err := s.gitExec("reset", "--hard", head); err != nil {
		return fmt.Errorf("reset: %w", err)
	}

	if _, err := s.gitExec("clean", "-fd"); err != nil {
		return fmt.Errorf("clean: %w", err)
	}

	return nil
}

// preserveVerdict is the guard's three-state answer to "does this working tree
// hold pipeline work that a hard reset would destroy?" (#297).
//
// The two-state version shipped with #289 collapsed "nothing is at risk" and
// "I could not tell" into a single `return nil`, and the caller read both as
// consent to hard-reset. Splitting them is the whole fix: only a positive
// determination may authorise destruction.
//
// preserveUndetermined is the zero value deliberately, so a path added later
// that returns without deciding fails toward keeping the work.
type preserveVerdict int

const (
	// preserveUndetermined: the guard could not establish what the tree holds.
	// Nothing may be destroyed on this verdict.
	preserveUndetermined preserveVerdict = iota
	// preserveNothingAtRisk: positively determined that no recorded deliverable
	// is sitting uncommitted. Resetting is safe.
	preserveNothingAtRisk
	// preservePreserved: a recorded deliverable was uncommitted and has been
	// committed as a recovery commit.
	preservePreserved
)

// issueNumberFromBranchRE extracts the issue number from the pipeline's
// standard feature-branch naming convention (feat/<N>-slug, fix/<N>-slug).
var issueNumberFromBranchRE = regexp.MustCompile(`^(?:feat|fix|docs)/(\d+)-`)

// issueNumberFromWorktreeRE matches the directory layout the worktree manager
// creates (`<worktree base>/<repo>-issue-<N>`, see
// internal/execution/worktree.go). Worktrees are created with
// `git worktree add --detach`, so from creation until the dev skill creates
// `feat/<N>-…` the branch name carries no issue number at all and the path is
// the only thing that does — the exact window #289 was killed in.
var issueNumberFromWorktreeRE = regexp.MustCompile(`-issue-(\d+)$`)

// devHandoffFileRE extracts the issue number from a dev handoff filename.
var devHandoffFileRE = regexp.MustCompile(`^dev-(\d+)\.json$`)

// pipelineStateDir is this checkout's pipeline state directory, resolved
// through layout.PipelineStateDir. A relative repoPath is made absolute first,
// so it names the same directory as before.
func (s *Service) pipelineStateDir() (string, error) {
	abs, err := filepath.Abs(s.repoPath)
	if err != nil {
		return "", fmt.Errorf("resolve repo path %q: %w", s.repoPath, err)
	}
	return layout.PipelineStateDir(abs)
}

// pipelineIssueNumber identifies which issue's handoff describes this checkout,
// trying every source that carries the number rather than the branch name
// alone. It reports an error — never a silent empty string — when no source
// answers, because "I don't know which run owns this tree" and "no run owns
// this tree" must not reach the caller as the same value.
func (s *Service) pipelineIssueNumber() (string, error) {
	branch, err := s.currentBranchName()
	if err != nil {
		return "", fmt.Errorf("read current branch: %w", err)
	}
	if m := issueNumberFromBranchRE.FindStringSubmatch(branch); m != nil {
		return m[1], nil
	}
	if m := issueNumberFromWorktreeRE.FindStringSubmatch(filepath.Base(s.repoPath)); m != nil {
		return m[1], nil
	}
	// Last resort: an unambiguous handoff in this checkout. Two or more and we
	// cannot say which run produced the dirty tree, so we decline rather than
	// guess — guessing wrong here commits one run's work under another's name.
	var matches []string
	if pipelineDir, dirErr := s.pipelineStateDir(); dirErr == nil {
		var globErr error
		matches, globErr = filepath.Glob(filepath.Join(pipelineDir, "dev-*.json"))
		if globErr == nil && len(matches) == 1 {
			if m := devHandoffFileRE.FindStringSubmatch(filepath.Base(matches[0])); m != nil {
				return m[1], nil
			}
		}
	}
	return "", fmt.Errorf("cannot identify the pipeline issue for checkout %s (branch %q, %d dev handoff(s) present)",
		s.repoPath, branch, len(matches))
}

// recordedDeliverableFiles reads the paths a dev handoff claims it produced.
//
// It accepts both shapes the pipeline has actually shipped: the documented
// object (`{"created": …, "modified": …, "deleted": …}`, see
// docs/CONTEXT_ARCHITECTURE.md) and the flat array of paths #240 wrote, which
// is recorded as a real production context in
// internal/orchestrator/gates/context_decode_test.go. Modelling only the object
// shape turned the flat variant into a parse error whose sole consequence was a
// log line — the reset then proceeded and took the deliverable with it.
func recordedDeliverableFiles(data []byte) ([]string, error) {
	var envelope struct {
		FilesChanged json.RawMessage `json:"files_changed"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return nil, fmt.Errorf("decode handoff: %w", err)
	}
	if len(envelope.FilesChanged) == 0 {
		return nil, fmt.Errorf("handoff has no files_changed field")
	}

	var obj struct {
		Created  []string `json:"created"`
		Modified []string `json:"modified"`
		Deleted  []string `json:"deleted"`
	}
	if err := json.Unmarshal(envelope.FilesChanged, &obj); err == nil {
		files := append([]string{}, obj.Created...)
		files = append(files, obj.Modified...)
		files = append(files, obj.Deleted...)
		return files, nil
	}

	var flat []string
	if err := json.Unmarshal(envelope.FilesChanged, &flat); err == nil {
		return flat, nil
	}

	return nil, fmt.Errorf("files_changed is neither an object nor an array of paths")
}

// preserveUnlandedDeliverable decides whether the current working tree holds
// pipeline work a hard reset would destroy, and commits it to the current
// branch as a recovery commit when it does (Issue #289 AC4).
//
// Every path that cannot answer returns preserveUndetermined with the reason,
// never a bare "nothing to preserve" (#297).
func (s *Service) preserveUnlandedDeliverable() (preserveVerdict, error) {
	status, err := s.Status()
	if err != nil {
		return preserveUndetermined, fmt.Errorf("status: %w", err)
	}
	if status.IsClean {
		// The one unconditionally honest "nothing to preserve": there is no
		// uncommitted content in this tree at all, whatever the branch name or
		// the handoff say.
		return preserveNothingAtRisk, nil
	}

	issue, err := s.pipelineIssueNumber()
	if err != nil {
		return preserveUndetermined, err
	}
	pipelineDir, err := s.pipelineStateDir()
	if err != nil {
		return preserveUndetermined, err
	}
	handoffPath := filepath.Join(pipelineDir, fmt.Sprintf("dev-%s.json", issue))
	data, err := os.ReadFile(handoffPath)
	if err != nil {
		// A dirty tree with no readable handoff is not "nothing to preserve" —
		// it is a tree whose contents nothing accounts for. A worktree-isolated
		// run whose Service was constructed on the main root looks exactly like
		// this, and its deliverable is real.
		return preserveUndetermined, fmt.Errorf("read %s: %w", handoffPath, err)
	}
	recorded, err := recordedDeliverableFiles(data)
	if err != nil {
		return preserveUndetermined, fmt.Errorf("parse %s: %w", handoffPath, err)
	}
	if len(recorded) == 0 {
		return preserveUndetermined, fmt.Errorf(
			"%s records no changed files, yet the working tree is dirty", handoffPath)
	}

	dirty := map[string]bool{}
	for _, f := range status.StagedFiles {
		dirty[f.Path] = true
	}
	for _, f := range status.UnstagedFiles {
		dirty[f.Path] = true
	}
	for _, f := range status.UntrackedFiles {
		dirty[f] = true
	}
	hasRecordedDeliverable := false
	for _, f := range recorded {
		if dirty[f] {
			hasRecordedDeliverable = true
			break
		}
	}
	if !hasRecordedDeliverable {
		// Positive determination: the run's own record of what it produced is
		// fully committed, so the dirt still in the tree is not the deliverable.
		return preserveNothingAtRisk, nil
	}

	if err := s.commitAll(fmt.Sprintf(
		"chore(#%s): preserve unlanded deliverable before pipeline reset", issue)); err != nil {
		return preserveUndetermined, err
	}
	log.Printf("git: ResetPipeline: preserved %d dev-context file(s) into a recovery commit for #%s before reset",
		len(recorded), issue)
	return preservePreserved, nil
}

// checkpointUncommitted commits the entire working tree so the hard reset that
// follows has nothing left to destroy. It is what an UNDETERMINED verdict buys:
// the tree still ends clean, which is ResetPipeline's contract, but the content
// ends up in history instead of in the bit bucket.
func (s *Service) checkpointUncommitted() error {
	return s.commitAll("chore: checkpoint uncommitted work before pipeline reset")
}

// commitAll stages and commits everything in the working tree, then makes sure
// the resulting commit is reachable by name. It refuses, leaving the work
// staged and uncommitted, when the staged changes hold a secret.
func (s *Service) commitAll(message string) error {
	addCmd := exec.Command("git", "add", "-A")
	addCmd.Dir = s.repoPath
	if out, err := addCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git add -A: %w: %s", err, string(out))
	}
	// Never publish the ephemeral Codex steering block (issue 1675).
	if _, err := codexprovision.SanitizeStagedAgentsMd(context.Background(), s.repoPath); err != nil {
		return fmt.Errorf("refusing to commit generated steering: %w", err)
	}
	// A later push publishes this commit, so scan it before it exists (#4434).
	if err := s.refuseStagedSecrets(context.Background()); err != nil {
		return err
	}
	commitCmd := exec.Command("git", "commit", "-m", message)
	commitCmd.Dir = s.repoPath
	if out, err := commitCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git commit: %w: %s", err, string(out))
	}
	return s.anchorDetachedHead()
}

// anchorDetachedHead points a branch at HEAD when the checkout is detached, so
// a commit made to rescue work is findable by name rather than surviving only
// in the reflog until gc collects it. Pipeline worktrees are created with
// `git worktree add --detach`, so for the reset path this is the common case,
// not the exotic one.
func (s *Service) anchorDetachedHead() error {
	branch, err := s.currentBranchName()
	if err != nil {
		return fmt.Errorf("read current branch: %w", err)
	}
	if branch != "" {
		return nil
	}
	head, err := s.headHash()
	if err != nil {
		return fmt.Errorf("get HEAD: %w", err)
	}
	name := fmt.Sprintf("nightgauge-checkpoint-%s", head[:12])
	cmd := exec.Command("git", "branch", name)
	cmd.Dir = s.repoPath
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git branch %s: %w: %s", name, err, string(out))
	}
	log.Printf("git: anchored detached rescue commit on branch %s", name)
	return nil
}

// reclaimPipelineStashes discards every stash the pipeline created in this
// repo, so a reset never silently leaves one behind (Issue #289 AC5).
//
// Drop, not pop, and the distinction is only apparent here: ResetPipeline's
// next act is a hard reset + clean, so anything popped into the tree is wiped
// milliseconds later. What AC5 guards against is an ORPHANED stash surviving
// the reset untracked, and dropping achieves that without the failure mode
// popping has — restoring stash A dirties the tree, which makes stash B
// unpoppable, so a pop-based reclaim can only ever clear one of them. (The
// reconcile sweep, which runs when no reset follows, defaults to restore for
// exactly the opposite reason: there, the content is all there is.)
//
// This used to match `[a-z-]+-\d+-baseline` against the raw stash list — a
// convention NOTHING wrote. The two producers in the tree created a stash with
// no message at all (`git stash --include-untracked`) and one messaged
// `pre-baseline`, so the reclaim had been dead code against its own producers
// since it was written, and every stash they took leaked by construction
// (#330). The producers now emit reclaim.StashName and this asks the one
// classifier who owns what, rather than re-deriving a naming rule that can
// drift from the code that writes it.
//
// Scoped to pipeline-owned stashes: an operator's own `git stash` is never
// popped by a pipeline reset. All of them are reclaimed, not just the first —
// "top of stack" was never a property of a leak.
func (s *Service) reclaimPipelineStashes() error {
	res, err := reclaim.SweepPipelineStashes(reclaim.StashSweepOptions{
		RepoRoot: s.repoPath,
		Action:   reclaim.StashDrop,
	})
	if err != nil {
		return err
	}
	for _, r := range res.Reclaimed {
		log.Printf("git: ResetPipeline: dropped pipeline stash %s (%s) before reset", r.Ref, r.Message)
	}
	for _, sk := range res.Skipped {
		if sk.Reason == reclaim.StashSkipUnowned {
			continue // an operator's stash is not ours to report on every reset
		}
		log.Printf("git: ResetPipeline: left pipeline stash %s in place (%s) — run `nightgauge stash sweep`",
			sk.Ref, sk.Reason)
	}
	if len(res.Errors) > 0 {
		return fmt.Errorf("stash reclaim: %s", strings.Join(res.Errors, "; "))
	}
	return nil
}

// currentBranchName returns the short name of the currently checked-out
// branch, or "" for a detached HEAD.
func (s *Service) currentBranchName() (string, error) {
	cmd := exec.Command("git", "symbolic-ref", "-q", "HEAD")
	cmd.Dir = s.repoPath
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		// -q: exit status 1 with nothing on stderr means HEAD is detached.
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 && strings.TrimSpace(stderr.String()) == "" {
			return "", nil
		}
		return "", fmt.Errorf("git symbolic-ref HEAD: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimPrefix(strings.TrimSpace(string(out)), "refs/heads/"), nil
}

// EnsureEpicBranch creates the epic branch from origin/main if it does not already
// exist on the remote. Returns (branchName, created, error). It is idempotent:
// if any remote branch matching epic/<epicNumber>-* already exists, it returns
// that branch name with created=false. After creating and pushing, the original
// branch is restored so the caller's working tree is unaffected.
//
// As with FindEpicBranch, epicNumber is #N of this checkout's repository and
// epicTitle is that issue's title; an epic in another repository gets no
// branch here (#2377).
func (s *Service) EnsureEpicBranch(epicNumber int, epicTitle string) (string, bool, error) {
	// Check for existing remote epic branch (no-op if already there)
	existing, err := s.FindEpicBranch(epicNumber)
	if err == nil {
		// Branch already exists
		return existing, false, nil
	}

	// Generate the target branch name
	branchName, err := GenerateBranchSlug("epic", epicNumber, epicTitle)
	if err != nil {
		return "", false, err
	}

	// Remember current branch to restore after checkout
	originalBranch, err := s.CurrentBranch()
	if err != nil {
		return "", false, fmt.Errorf("get current branch: %w", err)
	}

	// Determine base branch (DefaultBranch uses remote tracking refs)
	defaultBranch, err := s.DefaultBranch()
	if err != nil {
		defaultBranch = "main"
	}

	// Create branch locally from the default branch
	// resolveBranchHash accepts a plain branch name and checks local then remote refs
	if err := s.BranchCreateFrom(branchName, defaultBranch); err != nil {
		// BranchCreateFrom may check out the branch — ensure we restore even on failure
		_ = s.Checkout(originalBranch)
		return "", false, fmt.Errorf("create epic branch %s: %w", branchName, err)
	}

	// Push to remote
	if err := s.PushBranch(branchName); err != nil {
		_ = s.Checkout(originalBranch)
		return "", false, fmt.Errorf("push epic branch %s: %w", branchName, err)
	}

	// Restore original branch
	if err := s.Checkout(originalBranch); err != nil {
		return branchName, true, fmt.Errorf("restore branch %s after epic branch creation: %w", originalBranch, err)
	}

	return branchName, true, nil
}

// branchPrefixPriority is the deterministic priority list mapping label
// tokens to branch prefixes. The first token from this list found in the
// input label set wins, so the result is stable regardless of how GitHub
// orders labels in the API response.
var branchPrefixPriority = []struct {
	label  string
	prefix string
}{
	{"bug", "fix/"},
	{"documentation", "docs/"},
	{"docs", "docs/"},
	{"refactor", "refactor/"},
	{"test", "test/"},
	{"chore", "chore/"},
	{"maintenance", "chore/"},
}

// BranchPrefixFromLabels returns a branch prefix (with trailing slash)
// derived from the supplied labels. A leading "type:" namespace is stripped
// before matching, so both "bug" and "type:bug" resolve to "fix/". Returns
// "feat/" when no priority label matches.
func BranchPrefixFromLabels(labels []string) string {
	have := make(map[string]bool, len(labels))
	for _, raw := range labels {
		token := strings.ToLower(strings.TrimSpace(raw))
		token = strings.TrimPrefix(token, "type:")
		if token != "" {
			have[token] = true
		}
	}
	for _, entry := range branchPrefixPriority {
		if have[entry.label] {
			return entry.prefix
		}
	}
	return "feat/"
}

// ComposeBranchName is THE branch-name composer (#889). Every caller that
// turns an issue into a branch name goes through here — the CLI, the IPC
// server on behalf of the VSCode extension, and the pipeline skills. It is
// deliberately the only entry point that takes raw labels: a second composer
// that hardcodes a prefix brands every bug fix a feature, which is exactly
// what `ConcurrentPipelineManager` did before this existed.
func ComposeBranchName(labels []string, number int, title string) (string, error) {
	prefix := strings.TrimSuffix(BranchPrefixFromLabels(labels), "/")
	return GenerateBranchSlug(prefix, number, title)
}

// GenerateBranchSlug creates a branch name from an issue number and title.
//
// A title that already opens with the issue number contributes it only once
// (#889). Queue items reach this function with titles rendered for display,
// and some of those carry a leading "#227" / "227 " that the caller has no
// way to know about; prepending the number unconditionally produced
// `feat/227-227-per-operation-...`. Only a leading token that IS this issue's
// number is dropped, so a title whose first word is some other number ("404
// page returns 500") keeps it.
//
// A title that leaves no slug (empty, only the issue's own number, or only
// characters the slug drops) is an error, never `<prefix>/<number>-`. That name
// was pushed to origin once, from an issue fetch that came back without its
// title (#1915). Refusing here covers every caller, including future ones.
//
// The slug itself comes from issueslug.ForIssue — the one derivation, with the
// one length bound, that the knowledge scaffold also uses (#1901).
func GenerateBranchSlug(prefix string, number int, title string) (string, error) {
	slug := issueslug.ForIssue(number, title)
	if slug == "" {
		return "", fmt.Errorf("cannot name a branch for #%d: title %q leaves no slug", number, title)
	}
	return fmt.Sprintf("%s/%d-%s", prefix, number, slug), nil
}

var branchIssuePattern = regexp.MustCompile(`^[^/]+/(\d+)-`)

// ParseIssueNumberFromBranch extracts the issue number from a branch name like feat/123-title.
func ParseIssueNumberFromBranch(name string) (int, bool) {
	match := branchIssuePattern.FindStringSubmatch(name)
	if len(match) != 2 {
		return 0, false
	}
	var number int
	for _, ch := range match[1] {
		number = number*10 + int(ch-'0')
	}
	return number, true
}

// IssueNumberedCleanupPrefixes is GIT_WORKFLOW.md § Branch Naming plus
// pipeline-only epic/. Used by git branch-cleanup. Do not use
// ParseIssueNumberFromBranch as the allowlist — that matches any prefix,
// including operator wip/*.
var IssueNumberedCleanupPrefixes = []string{
	"feat", "fix", "docs", "chore", "refactor", "test", "epic",
}

// IsCleanupCandidate reports whether branch is an issue-numbered pipeline
// branch under one of IssueNumberedCleanupPrefixes (feat/123-…, docs/123-…,
// chore/123-…, …). Operator prefixes such as wip/ and branches with no issue
// number are never candidates.
func IsCleanupCandidate(branch string) bool {
	prefix, rest, ok := strings.Cut(branch, "/")
	if !ok || rest == "" {
		return false
	}
	allowed := false
	for _, p := range IssueNumberedCleanupPrefixes {
		if prefix == p {
			allowed = true
			break
		}
	}
	if !allowed {
		return false
	}
	_, ok = ParseIssueNumberFromBranch(branch)
	return ok
}

// RemoteRepoSlug returns the GitHub owner/repo from the origin remote URL.
func (s *Service) RemoteRepoSlug() (string, error) {
	// The configured URL, not `git remote get-url`: insteadOf rewrites are a
	// transport concern and must not change which repository this names.
	out, err := s.gitOutput("config", "--get", "remote.origin.url")
	if err != nil {
		return "", fmt.Errorf("get remote: origin has no configured URL: %w", err)
	}
	url := strings.TrimSpace(out)
	if url == "" {
		return "", fmt.Errorf("origin remote has no configured URLs")
	}
	return parseGitHubRemoteSlug(url)
}

// RequireOriginRepo returns an error unless the checkout's origin is the
// GitHub repository slug ("owner/name", matched case-insensitively), naming
// the repository it is instead. A branch such as epic/<N>-* names #N of the
// repository it is pushed to, so a command that creates, merges or deletes
// one for slug must act in a checkout of slug (#2388).
func (s *Service) RequireOriginRepo(slug string) error {
	got, err := s.RemoteRepoSlug()
	if err != nil {
		return fmt.Errorf("the checkout at %s is not a checkout of %s: its origin is unknown: %w", s.repoPath, slug, err)
	}
	if !strings.EqualFold(got, slug) {
		return fmt.Errorf("the checkout at %s is a checkout of %s, not %s", s.repoPath, got, slug)
	}
	return nil
}

// RepoPath returns the repository root path.
func (s *Service) RepoPath() string {
	return s.repoPath
}

// Root returns the git repository root directory (equivalent to `git rev-parse --show-toplevel`).
// NewService only opens a repository root, so this is the stored repoPath as
// the caller spelled it; a bare repository, which has no working tree, also
// answers repoPath.
func (s *Service) Root() (string, error) {
	top, err := s.worktreeTopLevel()
	if err != nil || sameDir(top, s.repoPath) {
		return s.repoPath, nil
	}
	return top, nil
}

func (s *Service) resolveBranchHash(name string) (string, error) {
	if hash, found, err := s.refHash("refs/heads/" + name); err == nil && found {
		return hash, nil
	}
	if hash, found, err := s.refHash("refs/remotes/origin/" + name); err == nil && found {
		return hash, nil
	}
	return "", fmt.Errorf("branch %s not found locally or on origin", name)
}

func parseGitHubRemoteSlug(url string) (string, error) {
	normalized := strings.TrimSuffix(url, ".git")

	switch {
	case strings.HasPrefix(normalized, "git@github.com:"):
		return strings.TrimPrefix(normalized, "git@github.com:"), nil
	case strings.HasPrefix(normalized, "ssh://git@github.com/"):
		return strings.TrimPrefix(normalized, "ssh://git@github.com/"), nil
	case strings.HasPrefix(normalized, "https://github.com/"):
		return strings.TrimPrefix(normalized, "https://github.com/"), nil
	case strings.HasPrefix(normalized, "http://github.com/"):
		return strings.TrimPrefix(normalized, "http://github.com/"), nil
	default:
		return "", fmt.Errorf("unsupported GitHub remote URL: %s", url)
	}
}

// statusCode converts a `git status --porcelain` status letter to a
// human-readable string.
func statusCode(code byte) string {
	switch code {
	case 'M', 'T':
		return "modified"
	case 'A':
		return "added"
	case 'D':
		return "deleted"
	case 'R':
		return "renamed"
	case 'C':
		return "copied"
	case '?':
		return "untracked"
	default:
		return "unknown"
	}
}

// CleanupMergedBranches removes local branches whose remote tracking branch
// no longer exists (i.e., was deleted after PR merge). Protects main/master
// and the currently checked-out branch. Returns the list of deleted branch names.
//
// It lives here rather than on execution.Manager (#1013). The IPC verb that
// calls it was its ONLY production caller, and it reached it through
// Server.execMgr — a field written by exactly one function, WithExecutionManager,
// which has zero callers. So `git.cleanupMergedBranches` returned "execution
// manager not initialized" on every invocation the extension ever made.
//
// The dependency was wrong, not merely unwired: cleaning branches needs a git
// checkout, not a stage runner. Wiring execMgr to satisfy it would also have
// revived execution.list, whose Go nil slice would flip that verb's wire value
// from [] to null and break two callers that dereference it immediately.
func (s *Service) CleanupMergedBranches() ([]string, error) {
	repoRoot := s.repoPath

	// Prune stale remote-tracking refs first. This is NOT best-effort: the
	// "[gone]" marker this function keys on only appears once the stale
	// remote-tracking ref is pruned. If the fetch fails — no network, expired
	// credentials, a remote that no longer resolves — nothing is ever marked
	// gone, the loop below matches nothing, and this returns ([], nil): a
	// clean "0 branches cleaned" that is indistinguishable from "there was
	// nothing to clean" (#166). Report it instead of guessing.
	prune := exec.Command("git", "fetch", "--prune")
	prune.Dir = repoRoot
	if out, err := prune.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("fetch --prune (required to detect merged branches): %w: %s",
			err, strings.TrimSpace(string(out)))
	}

	// Get current branch to protect it
	currentCmd := exec.Command("git", "rev-parse", "--abbrev-ref", "HEAD")
	currentCmd.Dir = repoRoot
	currentOut, err := currentCmd.Output()
	if err != nil {
		return nil, fmt.Errorf("get current branch: %w", err)
	}
	currentBranch := strings.TrimSpace(string(currentOut))

	// List local branches with their tracking status
	// Format: <branchname> <upstream:track> — "gone" means remote was deleted
	listCmd := exec.Command("git", "for-each-ref", "--format=%(refname:short) %(upstream:track)", "refs/heads/")
	listCmd.Dir = repoRoot
	listOut, err := listCmd.Output()
	if err != nil {
		return nil, fmt.Errorf("list branches: %w", err)
	}

	var deleted []string
	for _, line := range strings.Split(strings.TrimSpace(string(listOut)), "\n") {
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, " ", 2)
		branch := parts[0]
		track := ""
		if len(parts) > 1 {
			track = parts[1]
		}

		// Protect main, master, and current branch
		if branch == "main" || branch == "master" || branch == currentBranch {
			continue
		}

		// Delete branches whose remote tracking branch is gone
		if track == "[gone]" {
			delCmd := exec.Command("git", "branch", "-D", branch)
			delCmd.Dir = repoRoot
			if out, err := delCmd.CombinedOutput(); err == nil {
				deleted = append(deleted, branch)
			} else {
				// A branch git refuses to delete — most often one checked out
				// in another worktree — is silently absent from the returned
				// list, which reads as "not a candidate" rather than "tried
				// and failed". Name it so a persistent failure is visible.
				log.Printf("[WARN] cleanup: git branch -D %s failed (%v): %s",
					branch, err, strings.TrimSpace(string(out)))
			}
		}
	}

	return deleted, nil
}
