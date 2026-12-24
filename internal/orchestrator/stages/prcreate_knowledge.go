// pr-create's knowledge commit (#4400).
//
// The pipeline's untracked .nightgauge/ files are exhaust, which the commit
// owner (prcreate_commit.go) leaves out. In a repository that chose to track
// its knowledge base, the issue's own knowledge files are not exhaust: they
// belong in the issue's PR. They get a commit of their own, after the work
// commit, because the commit owner declines on the normal path, where
// feature-validate has already committed.
//
// Every outcome is non-fatal. Knowledge that cannot be committed stays on
// disk, the reason is logged, and the PR goes ahead without it.
package stages

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/nightgauge/nightgauge/internal/config"
)

// knowledgePathspec matches every file inside the issue's knowledge
// directories. The directory is found by issue number: its slug comes from the
// title at scaffold time, and titles change.
func knowledgePathspec(issueNumber int) string {
	return fmt.Sprintf(":(top,glob).nightgauge/knowledge/features/%d-*/**", issueNumber)
}

// knowledgeCommitMessage is deterministic, like CommitMessage.
func knowledgeCommitMessage(issueNumber int) string {
	return fmt.Sprintf("docs(#%d): record knowledge for issue #%d\n\n"+
		"Committed by pr-create: this repository tracks its knowledge base (#4400).\n",
		issueNumber, issueNumber)
}

// commitKnowledge commits issue N's uncommitted knowledge files, and nothing
// else, when the run's own worktree tracks its knowledge base. It reports
// whether it made a commit.
func (r *DeterministicPRCreateRunner) commitKnowledge(ctx context.Context, workdir string, snap PRCreateSnapshot) bool {
	if !r.ownsKnowledge(ctx, workdir, snap) {
		return false
	}
	r.defaultSecretStopHooks()
	skip := func(format string, args ...any) bool {
		log.Printf("pr-create: knowledge for #%d left uncommitted: %s", snap.IssueNumber, fmt.Sprintf(format, args...))
		return false
	}

	base := snap.BaseBranch
	if base == "" {
		base = defaultBaseBranch
	}
	files, unmerged, err := knowledgeChanges(ctx, workdir, snap.IssueNumber)
	if err != nil {
		return skip("git status failed: %s", truncateErr(err, 200))
	}
	if len(files) == 0 {
		return false
	}
	// Knowledge alone must never turn an empty branch into a PR.
	ahead, err := r.git.CommitsAhead(ctx, workdir, base)
	if err != nil {
		return skip("commits ahead of %s unknown: %s", base, truncateErr(err, 120))
	}
	if ahead == 0 {
		return skip("the branch has no commit ahead of %s", base)
	}
	if unmerged {
		return skip("unmerged index")
	}
	// Start from an index without these files: a refusal below must not leave
	// one staged for a later commit to take along, and `git add` rejects a path
	// whose deletion is already staged. Unstaging can change the list (a file
	// staged and then removed is gone), so read it again.
	pathspec := knowledgePathspec(snap.IssueNumber)
	if _, err := gitOutput(ctx, workdir, "reset", "-q", "--", pathspec); err != nil {
		return skip("could not unstage: %s", truncateErr(normalizeGhError(err), 200))
	}
	if files, _, err = knowledgeChanges(ctx, workdir, snap.IssueNumber); err != nil {
		return skip("git status failed: %s", truncateErr(err, 200))
	}
	if len(files) == 0 {
		return false
	}

	findings, err := r.scanKnowledge(ctx, workdir, files)
	switch {
	case errors.Is(err, errGitleaksUnavailable):
		log.Printf("pr-create: gitleaks is not installed; committing knowledge for #%d unscanned", snap.IssueNumber)
	case err != nil:
		return skip("secret scan did not run: %s", truncateErr(err, 200))
	case findings > 0:
		return skip("%d secret finding(s)", findings)
	default:
		// A clean answer counts only under the base's scanner config: this
		// branch could have silenced the finding (#3431).
		changed, err := r.knowledgeScannerChanges(ctx, workdir, base)
		if err != nil {
			return skip("could not check for scanner config changes: %s", truncateErr(err, 200))
		}
		if len(changed) > 0 {
			return skip("the branch or working tree changes scanner config (%s), so a clean scan is not trusted",
				strings.Join(changed, ", "))
		}
	}

	// Exactly the scanned files, by literal path.
	literal := make([]string, len(files))
	for i, f := range files {
		literal[i] = ":(top,literal)" + f
	}
	_, err = gitOutput(ctx, workdir, append([]string{"add", "-A", "--"}, literal...)...)
	if err == nil {
		// --only keeps anything else that is staged out of the commit.
		_, err = gitOutput(ctx, workdir, append([]string{"commit", "-q", "--only",
			"-m", knowledgeCommitMessage(snap.IssueNumber), "--"}, literal...)...)
	}
	if err != nil {
		if _, resetErr := gitOutput(ctx, workdir, "reset", "-q", "--", pathspec); resetErr != nil {
			log.Printf("pr-create: could not unstage knowledge for #%d: %s", snap.IssueNumber, truncateErr(normalizeGhError(resetErr), 200))
		}
		// Without git's stderr: a commit hook can print the secret it found.
		return skip("git commit failed: %v", err)
	}
	log.Printf("pr-create: committed %d knowledge file(s) for #%d", len(files), snap.IssueNumber)
	return true
}

// ownsKnowledge reports whether this run may commit and push the issue's
// knowledge: the worktree itself opted in, and HEAD is the issue's branch.
func (r *DeterministicPRCreateRunner) ownsKnowledge(ctx context.Context, workdir string, snap PRCreateSnapshot) bool {
	if r.git == nil || snap.IssueNumber <= 0 || !config.KnowledgeTracked(workdir) {
		return false
	}
	base := snap.BaseBranch
	if base == "" {
		base = defaultBaseBranch
	}
	branch, err := r.git.CurrentBranch(ctx, workdir)
	if err != nil {
		log.Printf("pr-create: knowledge for #%d left alone: branch unknown: %s", snap.IssueNumber, truncateErr(err, 120))
		return false
	}
	if branch == "" || branch == "HEAD" || branch == base || branch != snap.Branch {
		log.Printf("pr-create: knowledge for #%d left alone: HEAD is not issue branch %q", snap.IssueNumber, snap.Branch)
		return false
	}
	return true
}

// knowledgeScannerChanges asks scannerConfigChanges about the ref CommitsAhead
// measures against: origin's base, or the local one when origin has none.
func (r *DeterministicPRCreateRunner) knowledgeScannerChanges(ctx context.Context, workdir, base string) ([]string, error) {
	ref := "origin/" + base
	if _, err := gitOutput(ctx, workdir, "rev-parse", "--verify", "--quiet", ref+"^{commit}"); err != nil {
		ref = base
	}
	changed, err := r.scannerConfigChanges(ctx, workdir, ref)
	if err != nil {
		return nil, err
	}
	extended, err := changedExtendedConfigs(ctx, workdir, ref)
	return append(changed, extended...), err
}

// extendPath matches a `path = "..."` setting. Rules and allowlists use other
// values under similar keys; one that names no file is dropped by the caller.
var extendPath = regexp.MustCompile(`\bpath["']?\s*=\s*["']+([^"'\r\n]+)["']`)

// extendedConfigs lists the files that the repository's gitleaks config
// reaches through relative [extend] paths, relative to root. A path leading
// out of the repository is left out, so gitleaks fails to load it.
func extendedConfigs(root string) ([]string, error) {
	var found []string
	seen := map[string]bool{gitleaksConfigFile: true}
	for queue := []string{gitleaksConfigFile}; len(queue) > 0; queue = queue[1:] {
		data, err := os.ReadFile(filepath.Join(root, queue[0]))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read gitleaks config: %w", err)
		}
		for _, m := range extendPath.FindAllStringSubmatch(string(data), -1) {
			f := filepath.Clean(m[1])
			if !filepath.IsLocal(f) || seen[f] {
				continue
			}
			if info, err := os.Stat(filepath.Join(root, f)); err != nil || !info.Mode().IsRegular() {
				continue
			}
			seen[f] = true
			found = append(found, f)
			queue = append(queue, f)
		}
	}
	return found, nil
}

// changedExtendedConfigs lists the extended configs whose bytes on disk differ
// from the merge base of ref and HEAD: scannerConfigChanges knows only the
// root config, and an extended one can silence a finding just as well.
func changedExtendedConfigs(ctx context.Context, workdir, ref string) ([]string, error) {
	root, err := gitOutput(ctx, workdir, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, fmt.Errorf("find repository root: %w", err)
	}
	configs, err := extendedConfigs(root)
	if err != nil || len(configs) == 0 {
		return nil, err
	}
	mb, err := gitOutput(ctx, workdir, "merge-base", ref, "HEAD")
	if err != nil {
		return nil, fmt.Errorf("git merge-base %s HEAD: %w", ref, err)
	}
	var changed []string
	for _, f := range configs {
		data, err := os.ReadFile(filepath.Join(root, f))
		if err != nil {
			return nil, fmt.Errorf("read gitleaks config: %w", err)
		}
		// Not gitOutput: it trims. A failure means the base has no such file.
		cmd := exec.CommandContext(ctx, "git", "cat-file", "blob", mb+":"+filepath.ToSlash(f))
		cmd.Dir = root
		if blob, err := cmd.Output(); err != nil || !bytes.Equal(blob, data) {
			changed = append(changed, f)
		}
	}
	return changed, nil
}

// pushKnowledge publishes the knowledge commit to an already open PR, whose
// path in Run otherwise pushes nothing. committed says this run made the
// commit; an earlier run whose push failed left one that is found in history.
func (r *DeterministicPRCreateRunner) pushKnowledge(ctx context.Context, workdir string, snap PRCreateSnapshot, committed bool) {
	if !committed {
		if !r.ownsKnowledge(ctx, workdir, snap) {
			return
		}
		out, err := gitOutput(ctx, workdir, "log", "--format=%H",
			"origin/"+snap.Branch+"..HEAD", "--", knowledgePathspec(snap.IssueNumber))
		if err != nil {
			log.Printf("pr-create: could not check for unpushed knowledge for #%d: %s", snap.IssueNumber, truncateErr(normalizeGhError(err), 200))
			return
		}
		if out == "" {
			return
		}
	}
	if err := r.git.PushBranch(ctx, workdir, snap.Branch); err != nil {
		log.Printf("pr-create: knowledge for #%d not pushed to the open PR: %s", snap.IssueNumber, truncateErr(err, 200))
	}
}

// knowledgeChanges lists the issue's uncommitted knowledge files, relative to
// the repository root: untracked, modified, staged and deleted, never ignored.
func knowledgeChanges(ctx context.Context, workdir string, issueNumber int) (files []string, unmerged bool, err error) {
	// Not gitOutput: it trims, and a leading space is half of the first XY.
	cmd := exec.CommandContext(ctx, "git", "status", "--porcelain=v1", "-z",
		"--untracked-files=all", "--no-renames", "--", knowledgePathspec(issueNumber))
	cmd.Dir = workdir
	out, err := cmd.Output()
	if err != nil {
		return nil, false, normalizeGhError(err)
	}
	for _, entry := range strings.Split(string(out), "\x00") {
		if len(entry) < 4 { // "XY " and a path
			continue
		}
		unmerged = unmerged || isUnmergedXY(entry[:2])
		files = append(files, entry[3:])
	}
	return files, unmerged, nil
}

// knowledgeScanSource holds every file knowledgePathspec can match.
const knowledgeScanSource = ".nightgauge/knowledge"

// defaultScanKnowledge runs gitleaks over the listed files and returns the
// finding count. They are uncommitted, so no log range covers them; a copy in a
// temporary directory scans these files and nothing else.
func defaultScanKnowledge(ctx context.Context, workdir string, files []string) (int, error) {
	bin, err := exec.LookPath("gitleaks")
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return 0, errGitleaksUnavailable
		}
		return 0, fmt.Errorf("find gitleaks: %w", err)
	}
	root, err := gitOutput(ctx, workdir, "rev-parse", "--show-toplevel")
	if err != nil {
		return 0, fmt.Errorf("find repository root: %w", err)
	}
	tmp, err := os.MkdirTemp("", "nightgauge-knowledge-scan-")
	if err != nil {
		return 0, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()

	copied := 0
	for _, f := range files {
		ok, err := copyForScan(filepath.Join(root, f), filepath.Join(tmp, f))
		if err != nil {
			return 0, fmt.Errorf("copy for scan: %w", err)
		}
		if ok {
			copied++
		}
	}
	if copied == 0 {
		return 0, nil // only deletions
	}

	// gitleaks resolves a relative [extend] path against its working directory.
	// These copies sit outside the scanned source.
	configs, err := extendedConfigs(root)
	if err != nil {
		return 0, err
	}
	for _, f := range configs {
		if strings.HasPrefix(filepath.ToSlash(f), knowledgeScanSource+"/") {
			return 0, fmt.Errorf("gitleaks config extends %s, a knowledge file", f)
		}
		data, err := os.ReadFile(filepath.Join(root, f))
		if err != nil {
			return 0, fmt.Errorf("read gitleaks config: %w", err)
		}
		dst := filepath.Join(tmp, f)
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			return 0, err
		}
		if err := os.WriteFile(dst, data, 0o600); err != nil {
			return 0, err
		}
	}

	// Run inside the copy with a relative source, so the config's path rules see
	// repository-relative paths and not the temporary directory's own.
	args := []string{"detect", "--no-git", "--source", knowledgeScanSource, "--no-banner"}
	cfg := filepath.Join(root, gitleaksConfigFile)
	if _, err := os.Stat(cfg); err == nil {
		args = append(args, "--config", cfg)
	} else if !errors.Is(err, os.ErrNotExist) {
		return 0, fmt.Errorf("read gitleaks config: %w", err)
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = tmp
	out, err := cmd.CombinedOutput()
	return gitleaksFindings(out, err)
}

// copyForScan writes what git would store for src to dst, after a newline. It
// returns false for a deleted file. A symlink's blob is its target text, so it
// is never followed. gitleaks sniffs the first bytes and silently skips what
// looks binary (a "%PDF" heading is enough); the newline defeats that.
func copyForScan(src, dst string) (bool, error) {
	info, err := os.Lstat(src)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var data []byte
	switch {
	case info.Mode()&os.ModeSymlink != 0:
		target, err := os.Readlink(src)
		if err != nil {
			return false, err
		}
		data = []byte(target)
	case info.Mode().IsRegular():
		if data, err = os.ReadFile(src); err != nil {
			return false, err
		}
	default:
		// A nested repository, for one, is listed as a directory.
		return false, fmt.Errorf("%s is not a regular file", src)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return false, err
	}
	return true, os.WriteFile(dst, append([]byte("\n"), data...), 0o600)
}

// workCommitExclusions is what the work commit leaves out: the pipeline's
// exhaust and, where knowledge is tracked, the issue's knowledge files. A
// modified tracked one counts as work and would be committed unscanned.
func workCommitExclusions(workdir string, issueNumber int, exhaust []string) []string {
	if issueNumber <= 0 || !config.KnowledgeTracked(workdir) {
		return exhaust
	}
	return append(append([]string(nil), exhaust...), knowledgePathspec(issueNumber))
}
