package stages

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"

	"github.com/nightgauge/nightgauge/internal/scan"
)

// gateSecurityScan is the gate name pr-create Step 2.5.4 records when the
// diff secret scan blocks the PR (#2677).
const gateSecurityScan = "security_scan"

// scannerDiffSecrets and scannerGitleaks name what tripped a security_scan
// stop. The rescan re-judges every stop with both, whatever the name.
const (
	scannerDiffSecrets = "diff-secrets"
	scannerGitleaks    = "gitleaks"
)

// prCreateGateStop is pr-create-gate-stop-{N}.json, the record the pr-create
// skill writes before a blocking exit. Same shape the skill writes.
type prCreateGateStop struct {
	Gate      string `json:"gate"`
	Scanner   string `json:"scanner,omitempty"`
	Reason    string `json:"reason"`
	HeadSHA   string `json:"head_sha"`
	CreatedAt string `json:"created_at"`
}

func gateStopName(issueNumber int) string {
	return fmt.Sprintf("pr-create-gate-stop-%d.json", issueNumber)
}

// defaultReadGateStop returns the record, nil when none exists, or an error
// when one exists but cannot be read or parsed.
func defaultReadGateStop(workdir string, issueNumber int) (*prCreateGateStop, error) {
	path := pipelineContextPath(workdir, gateStopName(issueNumber))
	if path == "" {
		return nil, nil
	}
	data, err := readFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read gate-stop record: %w", err)
	}
	var rec prCreateGateStop
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil, fmt.Errorf("parse gate-stop record: %w", err)
	}
	return &rec, nil
}

func defaultWriteGateStop(workdir string, issueNumber int, rec prCreateGateStop) error {
	path := pipelineContextPath(workdir, gateStopName(issueNumber))
	if path == "" {
		return fmt.Errorf("resolve gate-stop record path for %q", workdir)
	}
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal gate-stop record: %w", err)
	}
	return writeFileAtomic(path, data)
}

func defaultRemoveGateStop(workdir string, issueNumber int) error {
	path := pipelineContextPath(workdir, gateStopName(issueNumber))
	if path == "" {
		return nil
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove gate-stop record: %w", err)
	}
	return nil
}

// rescanSecurityStop re-judges a recorded security_scan gate stop (#3419).
//
// With no record, or a record for another gate, it is a no-op. Otherwise:
//
//   - a record naming no commit, or a HEAD that is not snap.Branch, stays
//     blocked: the history cannot be judged;
//   - while the recorded commit is still an ancestor of HEAD, the stop holds:
//     the secret is in the history the push would publish;
//   - once it is not, gitleaks runs over <base>..HEAD (the pre-push
//     invocation) and the diff scan over <base>...HEAD. Both clean clears the
//     record (blocked is nil; the caller creates the PR). Any finding keeps
//     the stop and rewrites the record at the scanned HEAD;
//   - before either scan, a scanner config or ignore file, or a config file
//     the scanner config extends, that differs from the merge base, in history
//     or in the working tree, keeps the stop. So does a changed directory or
//     symbolic link that an extended path goes through.
//
// Every check that cannot run — the ancestry query, the scanner config
// check, gitleaks missing or failing, the diff scan — fails closed: blocked, record untouched.
func (r *DeterministicPRCreateRunner) rescanSecurityStop(ctx context.Context, workdir string, snap *PRCreateSnapshot) *PRCreateResult {
	r.defaultSecretStopHooks()
	blocked := func(detail string) *PRCreateResult {
		return &PRCreateResult{Path: CreatePathBlocked, Reason: ReasonSecurityScanFailed, Detail: detail}
	}
	rec, err := r.readGateStop(workdir, snap.IssueNumber)
	if err != nil {
		// A record exists but cannot be read: its gate is unknown, so fail
		// closed rather than open a PR around it.
		return blocked(fmt.Sprintf("unreadable %s (remove it after checking the diff): %s", gateStopName(snap.IssueNumber), truncateErr(err, 200)))
	}
	if rec == nil || rec.Gate != gateSecurityScan {
		return nil
	}
	sha := strings.TrimSpace(rec.HeadSHA)
	if sha == "" {
		return blocked(fmt.Sprintf("%s names no commit, so the history cannot be judged (%s)", gateStopName(snap.IssueNumber), rec.Reason))
	}

	base := snap.BaseBranch
	if strings.TrimSpace(base) == "" {
		base = defaultBaseBranch
	}
	if strings.HasPrefix(base, "-") {
		return blocked(fmt.Sprintf("invalid base ref %q; the rescan cannot judge it", base))
	}
	// The scans read HEAD, but the runner pushes snap.Branch: a clean scan only
	// clears the stop when HEAD is that branch.
	if r.git != nil {
		if cur, err := r.git.CurrentBranch(ctx, workdir); err != nil || cur != snap.Branch {
			return blocked(fmt.Sprintf("HEAD is not branch %s; the rescan cannot judge it", snap.Branch))
		}
	}

	// History check: a fix committed on top leaves the secret in history.
	ancestor, err := r.isAncestor(ctx, workdir, sha)
	if err != nil {
		return blocked(fmt.Sprintf("could not check whether %s is in the branch history: %s", shortSHA(sha), truncateErr(err, 200)))
	}
	if ancestor {
		return blocked(fmt.Sprintf("commit %s that tripped the secret scan is still in the branch history; "+
			"rewrite the history to drop it (for example an interactive rebase that removes the secret), then retry (%s)",
			shortSHA(sha), rec.Reason))
	}

	// The scanners read their config and ignore files from the working tree,
	// so a committed, uncommitted or untracked edit to them could silence the
	// finding (#3431).
	changed, err := r.scannerConfigChanges(ctx, workdir, base)
	if err != nil {
		return blocked(fmt.Sprintf("could not check %s and the working tree for scanner config changes: %s",
			base, truncateErr(err, 200)))
	}
	if len(changed) > 0 {
		return blocked(fmt.Sprintf("the branch or working tree changes scanner config (%s), so a clean rescan cannot clear the stop; "+
			"land that change separately, then retry", strings.Join(changed, ", ")))
	}

	// Re-judge scans: gitleaks over the history, then the changed files.
	leaks, err := r.gitleaksScan(ctx, workdir, base)
	if err != nil {
		if errors.Is(err, scan.ErrGitleaksUnavailable) {
			return blocked("gitleaks is not installed; the stop cannot be re-judged")
		}
		return blocked(fmt.Sprintf("gitleaks rescan of %s..HEAD could not run: %s", base, truncateErr(err, 200)))
	}
	res, err := r.diffScan(ctx, scan.DiffSecretsOptions{Workdir: workdir, Base: base})
	if err != nil {
		return blocked(fmt.Sprintf("diff secret rescan could not run: %s", truncateErr(err, 200)))
	}
	if leaks == 0 && res.Critical == 0 {
		if err := r.removeGateStop(workdir, snap.IssueNumber); err != nil {
			return blocked(truncateErr(err, 200))
		}
		snap.SecurityScan = "passed"
		snap.SecurityStopCleared = true
		return nil
	}

	scanner := scannerDiffSecrets
	var parts []string
	if leaks > 0 {
		scanner = scannerGitleaks
		parts = append(parts, fmt.Sprintf("%d gitleaks finding(s) in %s..HEAD", leaks, base))
	}
	if res.Critical > 0 {
		parts = append(parts, fmt.Sprintf("%d critical secret finding(s) in the changed files", res.Critical))
	}
	reason := strings.Join(parts, "; ")
	out := blocked(reason)
	if err := r.writeGateStop(workdir, snap.IssueNumber, prCreateGateStop{
		Gate:      gateSecurityScan,
		Scanner:   scanner,
		Reason:    reason,
		HeadSHA:   res.HeadSHA,
		CreatedAt: r.now().UTC().Format(time.RFC3339),
	}); err != nil {
		out.Detail = fmt.Sprintf("%s (record not refreshed: %s)", reason, truncateErr(err, 200))
	}
	return out
}

func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

// hexSHA matches an abbreviated or full object name. Anything else in the
// record (a ref name, an option) is refused rather than resolved.
var hexSHA = regexp.MustCompile(`^[0-9a-fA-F]{7,64}$`)

// defaultIsAncestor reports whether sha is an ancestor of (or equal to) HEAD.
// A sha that names no commit in the object database is not an ancestor: a
// commit that no longer exists cannot be in history. Any other failure is an
// error, which the caller treats as blocked.
func defaultIsAncestor(ctx context.Context, workdir, sha string) (bool, error) {
	if !hexSHA.MatchString(sha) {
		return false, fmt.Errorf("recorded head_sha %q is not a commit id", sha)
	}
	if _, err := gitOutput(ctx, workdir, "rev-parse", "--git-dir"); err != nil {
		return false, fmt.Errorf("not a git repository: %w", err)
	}
	if _, err := gitOutput(ctx, workdir, "rev-parse", "--verify", "--quiet", sha+"^{commit}"); err != nil {
		if gitAnsweredNo(err) {
			return false, nil
		}
		return false, err
	}
	_, err := gitOutput(ctx, workdir, "merge-base", "--is-ancestor", sha, "HEAD")
	if err == nil {
		return true, nil
	}
	if gitAnsweredNo(err) {
		return false, nil
	}
	return false, err
}

// gitAnsweredNo reports git's exit status 1: the answer "no" from
// `rev-parse --verify --quiet` and `merge-base --is-ancestor`, as opposed to
// a failure (128 and other codes).
func gitAnsweredNo(err error) bool {
	var exitErr *exec.ExitError
	return errors.As(err, &exitErr) && exitErr.ExitCode() == 1
}

// defaultGitleaksScan runs gitleaks over <base>..HEAD and returns the finding
// count. scan.GitleaksDetectArgs neutralizes the repository's diff attributes
// and drivers, which could otherwise hide the branch's added lines (#3828).
func defaultGitleaksScan(ctx context.Context, workdir, base string) (int, error) {
	return scan.RunGitleaks(ctx, workdir, base+"..HEAD", nil)
}

// defaultSecretStopHooks fills any hook a runner built without
// NewDeterministicPRCreateRunner left nil, so the rescan never runs on a nil
// function.
func (r *DeterministicPRCreateRunner) defaultSecretStopHooks() {
	if r.diffScan == nil {
		r.diffScan = scan.RunDiffSecretsScan
	}
	if r.readGateStop == nil {
		r.readGateStop = defaultReadGateStop
	}
	if r.writeGateStop == nil {
		r.writeGateStop = defaultWriteGateStop
	}
	if r.removeGateStop == nil {
		r.removeGateStop = defaultRemoveGateStop
	}
	if r.now == nil {
		r.now = time.Now
	}
	if r.isAncestor == nil {
		r.isAncestor = defaultIsAncestor
	}
	if r.gitleaksScan == nil {
		r.gitleaksScan = defaultGitleaksScan
	}
	if r.scanKnowledge == nil {
		r.scanKnowledge = defaultScanKnowledge
	}
	if r.scannerConfigChanges == nil {
		r.scannerConfigChanges = defaultScannerConfigChanges
	}
}

// scannerConfigPaths are the gitleaks config and ignore files the scanner
// can read from the root of the working tree. The .gitleaks.<ext> names are
// those gitleaks 8.30.1 looks up (#4547); check them again when
// scripts/install-gitleaks.sh changes the version. With a regular
// .gitleaks.toml only .gitleaks.json wins over it; the others load when
// .gitleaks.toml is not a regular file.
//
// gitleaks also looks up a bare .gitleaks, left out here: it too loads only when
// .gitleaks.toml is not a regular file, and reading that already fails closed.
// Listing it would make a .gitleaks/ directory a permanent read error.
var scannerConfigPaths = []string{
	gitleaksConfigFile,
	gitleaksJSONConfigFile,
	".gitleaks.yaml",
	".gitleaks.yml",
	".gitleaks.properties",
	".gitleaks.props",
	".gitleaks.prop",
	".gitleaks.hcl",
	".gitleaks.tfvars",
	".gitleaks.dotenv",
	".gitleaks.env",
	".gitleaks.ini",
	".gitleaksignore",
}

const (
	gitleaksConfigFile = ".gitleaks.toml"
	// gitleaksJSONConfigFile wins over gitleaksConfigFile when both exist.
	// Despite its name, gitleaks parses it as TOML.
	gitleaksJSONConfigFile = ".gitleaks.json"
)

// defaultScannerConfigChanges lists the scanner config files that differ
// between the merge base of base and HEAD and what gitleaks will read (#3431).
//
// The merge base, not the base tip, so a config change landed on base after
// the branch forked is not charged to the branch. The comparison is of the
// bytes on disk against the merge-base blob, not git's view of the index:
// assume-unchanged and skip-worktree bits hide edits from git diff, and an
// untracked or gitignored file is still read. Names match case-insensitively
// because a case-insensitive filesystem opens .GitLeaks.toml as
// .gitleaks.toml. Committed changes since the merge base count too, even
// when the working tree has since reverted them. Files the config extends are
// held to the same comparison (addExtendedConfigChanges), and the result can
// name a directory or symbolic link their paths go through.
func defaultScannerConfigChanges(ctx context.Context, workdir, base string) ([]string, error) {
	mb, err := gitOutput(ctx, workdir, "merge-base", base, "HEAD")
	if err != nil {
		return nil, fmt.Errorf("git merge-base %s HEAD: %w", base, err)
	}
	var pathspecs []string
	for _, p := range scannerConfigPaths {
		pathspecs = append(pathspecs, ":(icase)"+p)
	}
	committed, err := gitOutput(ctx, workdir, append([]string{"diff", "--name-only", mb + "...HEAD", "--"}, pathspecs...)...)
	if err != nil {
		return nil, fmt.Errorf("git diff %s...HEAD: %w", mb, err)
	}
	baseNames, err := gitOutput(ctx, workdir, "ls-tree", "--name-only", mb)
	if err != nil {
		return nil, fmt.Errorf("git ls-tree %s: %w", mb, err)
	}
	entries, err := os.ReadDir(workdir)
	if err != nil {
		return nil, fmt.Errorf("read working tree: %w", err)
	}
	seen := map[string]bool{}
	var changed []string
	add := func(name string) {
		if !seen[name] {
			seen[name] = true
			changed = append(changed, name)
		}
	}
	for _, name := range strings.Fields(committed) {
		add(name)
	}
	for _, cfg := range scannerConfigPaths {
		baseName := ""
		for _, n := range strings.Split(baseNames, "\n") {
			if strings.EqualFold(n, cfg) {
				baseName = n
				break
			}
		}
		var baseBlob []byte
		if baseName != "" {
			cmd := exec.CommandContext(ctx, "git", "cat-file", "blob", mb+":"+baseName)
			cmd.Dir = workdir
			if baseBlob, err = cmd.Output(); err != nil {
				return nil, fmt.Errorf("git cat-file %s:%s: %w", mb, baseName, err)
			}
		}
		onDisk := false
		for _, e := range entries {
			if !strings.EqualFold(e.Name(), cfg) {
				continue
			}
			onDisk = true
			data, err := readRegularFile(filepath.Join(workdir, e.Name()))
			if err != nil {
				return nil, fmt.Errorf("read %s: %w", e.Name(), err)
			}
			if baseName == "" || e.Name() != baseName || !bytes.Equal(data, baseBlob) {
				add(e.Name())
			}
		}
		if baseName != "" && !onDisk {
			add(baseName)
		}
	}
	if err := addExtendedConfigChanges(ctx, workdir, mb, add); err != nil {
		return nil, err
	}
	sort.Strings(changed)
	return changed, nil
}

// gitleaksMaxExtend is how many extended configs gitleaks loads after the root
// one: maxExtendDepth in config/config.go of gitleaks 8.30.1. Check it again
// when scripts/install-gitleaks.sh changes the version.
const gitleaksMaxExtend = 2

// addExtendedConfigChanges runs addExtendChainChanges from .gitleaks.json and
// from .gitleaks.toml. Both, although gitleaks prefers the first (#4547): the
// knowledge scan shares this check and names .gitleaks.toml explicitly.
func addExtendedConfigChanges(ctx context.Context, workdir, mb string, add func(string)) error {
	for _, root := range []string{gitleaksJSONConfigFile, gitleaksConfigFile} {
		if err := addExtendChainChanges(ctx, workdir, mb, root, add); err != nil {
			return err
		}
	}
	return nil
}

// addExtendChainChanges calls add for each file the config named root on disk
// extends, directly or through another extended file, that differs from the
// merge base mb: such a file can silence a finding as well as the root config
// can (#4407). A file that is missing on either side, cannot be read, is not a
// regular file or is not valid TOML counts as changed. A missing root extends
// nothing.
//
// Paths resolve the way gitleaks resolves them: against its working directory,
// the repository root, at every level, not against the config that names them.
// gitleaks does not clean the path, so neither does this: when conf is a
// symbolic link, conf/../a.toml is beside the link's target (#4548). Every
// directory and link on the way is held to the merge base too
// (walkExtendPath). The loop bound matches gitleaks and ends a cycle. A file
// that is named by an absolute path or lies outside the repository is not
// reported, but is still followed.
func addExtendChainChanges(ctx context.Context, workdir, mb, root string, add func(string)) error {
	data, err := readRegularFile(filepath.Join(workdir, root))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", root, err)
	}
	// A root config that does not parse makes gitleaks fail, which keeps the stop.
	next, parseErr := gitleaksExtendPath(data)
	for i := 0; i < gitleaksMaxExtend && parseErr == nil && next != ""; i++ {
		file, rel, inRepo := next, "", false
		if !filepath.IsAbs(next) {
			// Not filepath.Join, which cleans the path.
			file = workdir + string(filepath.Separator) + next
			if rel, inRepo, err = walkExtendPath(ctx, workdir, mb, next, add); err != nil {
				return fmt.Errorf("resolve %s: %w", next, err)
			}
		}
		data, readErr := readRegularFile(file)
		if readErr == nil {
			next, parseErr = gitleaksExtendPath(data)
		}
		if inRepo {
			same := false
			if readErr == nil && parseErr == nil {
				if same, err = matchesMergeBase(ctx, workdir, mb, rel, data); err != nil {
					return err
				}
			}
			if !same {
				add(rel)
			}
		}
		if readErr != nil {
			return nil
		}
	}
	return nil
}

// Bounds for walkExtendPath, from Linux path resolution: at most 40 symbolic
// links, which ends a loop, and 4096 bytes. gitleaks cannot open more there.
const (
	extendMaxLinks   = 40
	extendMaxPathLen = 4096
)

// walkExtendPath resolves next, a relative [extend] path, from workdir one
// component at a time, as the operating system does. It calls add for each
// symbolic link in the repository on the way that differs from the merge base
// mb, and each directory that was not one at mb or is not one at HEAD; what a
// directory holds is not compared. With none reported, a path that
// stays in the repository leads where it did at mb. It returns the slash-separated path of the final file relative to the
// repository root, and whether that is in the repository. The walk stops at a
// component that cannot be passed, which it returns; opening the path fails
// there too.
func walkExtendPath(ctx context.Context, workdir, mb, next string, add func(string)) (string, bool, error) {
	if len(next) > extendMaxPathLen {
		return "", false, fmt.Errorf("path is longer than %d bytes", extendMaxPathLen)
	}
	root, err := filepath.EvalSymlinks(workdir)
	if err != nil {
		return "", false, err
	}
	if root, err = filepath.Abs(root); err != nil {
		return "", false, err
	}
	locate := func(p string) (string, bool, error) {
		rel, err := filepath.Rel(root, p)
		return filepath.ToSlash(rel), err == nil && filepath.IsLocal(rel), err
	}
	// cur never contains a symbolic link, so its lexical parent is its real one.
	cur, links := root, 0
	checked := map[string]bool{".": true} // directories; the root needs no check
	pending := strings.Split(filepath.ToSlash(next), "/")
	for len(pending) > 0 {
		comp := pending[0]
		pending = pending[1:]
		switch comp {
		case "", ".":
			continue
		case "..":
			cur = filepath.Dir(cur)
			continue
		}
		p := filepath.Join(cur, comp)
		info, err := os.Lstat(p)
		if err != nil {
			return locate(p)
		}
		rel, inRepo, err := locate(p)
		if err != nil {
			return "", false, err
		}
		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			if links++; links > extendMaxLinks {
				return "", false, fmt.Errorf("more than %d symbolic links", extendMaxLinks)
			}
			target, err := os.Readlink(p)
			if err != nil {
				return "", false, err
			}
			if inRepo {
				same, err := hasGitMode(ctx, workdir, mb, rel, gitModeSymlink)
				if err == nil && same {
					same, err = matchesMergeBase(ctx, workdir, mb, rel, []byte(target))
				}
				if err != nil {
					return "", false, err
				}
				if !same {
					add(rel)
				}
			}
			if filepath.IsAbs(target) {
				cur = string(filepath.Separator)
			}
			pending = append(strings.Split(filepath.ToSlash(target), "/"), pending...)
		case info.IsDir():
			cur = p
			if !inRepo || checked[rel] {
				continue
			}
			checked[rel] = true
			// HEAD as well, so a committed swap reverted on disk still counts.
			for _, rev := range []string{mb, "HEAD"} {
				same, err := hasGitMode(ctx, workdir, rev, rel, gitModeTree)
				if err != nil {
					return "", false, err
				}
				if !same {
					add(rel)
					break
				}
			}
		default:
			// A file. With components left, the path cannot be opened.
			return rel, inRepo, nil
		}
	}
	return locate(cur)
}

// Modes git ls-tree prints.
const (
	gitModeTree    = "040000"
	gitModeSymlink = "120000"
)

// hasGitMode reports whether rel exists in rev with the given mode.
func hasGitMode(ctx context.Context, workdir, rev, rel, mode string) (bool, error) {
	out, err := gitOutput(ctx, workdir, "ls-tree", "--full-tree", rev, "--", ":(top,literal)"+rel)
	if err != nil {
		return false, fmt.Errorf("git ls-tree %s: %w", rev, err)
	}
	return strings.HasPrefix(out, mode+" "), nil
}

// readRegularFile reads path, refusing a device or FIFO: the branch chooses the
// path or what is at it, and reading one could block or never end.
func readRegularFile(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	return os.ReadFile(path)
}

// matchesMergeBase reports whether data equals the blob at rel in mb and no
// commit since mb changed that file. A blob git cannot read is a mismatch.
func matchesMergeBase(ctx context.Context, workdir, mb, rel string, data []byte) (bool, error) {
	// Not gitOutput: it trims.
	cmd := exec.CommandContext(ctx, "git", "cat-file", "blob", mb+":"+rel)
	cmd.Dir = workdir
	blob, err := cmd.Output()
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if err != nil || !bytes.Equal(blob, data) {
		return false, nil
	}
	committed, err := gitOutput(ctx, workdir, "diff", "--name-only", mb+"...HEAD", "--", ":(top,literal)"+rel)
	if err != nil {
		return false, fmt.Errorf("git diff %s...HEAD: %w", mb, err)
	}
	return committed == "", nil
}

// gitleaksExtendPath returns the path under [extend] in a gitleaks config, or
// "" when it sets none. It uses the TOML parser gitleaks uses, not a regexp,
// because TOML can spell the key several ways.
func gitleaksExtendPath(data []byte) (string, error) {
	var cfg struct {
		Extend struct {
			Path string
		}
	}
	if err := toml.Unmarshal(data, &cfg); err != nil {
		return "", err
	}
	return cfg.Extend.Path, nil
}
