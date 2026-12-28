package recall

import (
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nightgauge/nightgauge/internal/knowledge/okf"
)

const (
	// commitMark starts the line gitLog prints for a commit. No status starts with it.
	commitMark = "\x01"
	// maxSymbolicRefs is how many symbolic refs git follows.
	maxSymbolicRefs = 5
	// The length of a commit name in hex.
	sha1HexLen   = 40
	sha256HexLen = 64
)

// errLogOutput means that git log printed something parseLog does not know.
var errLogOutput = errors.New("unexpected git log output")

// commitTimes returns when each document's file was added to git: the committer
// date of the commit that added it, in the history of the checkout it is in. A
// document without an answer is one that git does not track.
//
// The documents come from several repositories, but at most one git process runs,
// and none when no document is in a repository with a commit. One `git log` walks
// all the histories, with the other object stores as alternates. That needs each
// checkout's HEAD commit up front, which is read from its files.
//
// The times are not cached: they change with HEAD, not with the files.
func commitTimes(workdir string, docs []*Document) (map[*Document]time.Time, error) {
	root, err := filepath.Abs(workdir)
	if err != nil {
		return nil, err
	}

	type file struct {
		doc  *Document
		repo *checkout
		path string // slash path in the repository
	}
	var (
		files     []file
		repos     []*checkout // those with a commit
		tips      []string
		pathspecs []string
		wanted    = map[string]bool{}
		checkouts = checkoutFinder{}
	)
	for _, d := range docs {
		abs := filepath.Join(root, d.Path)
		repo, err := checkouts.find(filepath.Dir(abs))
		if err != nil {
			return nil, err
		}
		if repo == nil || repo.tip == "" {
			continue
		}
		rel, err := filepath.Rel(repo.top, abs)
		if err != nil {
			return nil, err
		}
		f := file{doc: d, repo: repo, path: filepath.ToSlash(rel)}
		files = append(files, f)
		wanted[f.path] = true
		if !slices.ContainsFunc(repos, func(r *checkout) bool { return r.top == repo.top }) {
			repos = append(repos, repo)
		}
		if !slices.Contains(tips, repo.tip) {
			tips = append(tips, repo.tip)
		}
		if spec := knowledgePathspec(f.path); !slices.Contains(pathspecs, spec) {
			pathspecs = append(pathspecs, spec)
		}
	}
	if len(tips) == 0 {
		return nil, nil
	}

	var added map[string]map[string]time.Time
	out, err := gitLog(repos, tips, pathspecs)
	if err == nil {
		added, err = parseLog(out, tips, wanted)
	}
	if err != nil {
		names := make([]string, len(repos))
		for i, r := range repos {
			names[i] = r.name()
		}
		return nil, fmt.Errorf("read when entries were committed in %s: %w", strings.Join(names, ", "), err)
	}
	times := make(map[*Document]time.Time, len(files))
	for _, f := range files {
		if t := added[f.repo.tip][f.path]; !t.IsZero() {
			times[f.doc] = t
		}
	}
	return times, nil
}

// knowledgePathspec is the knowledge directory that holds path, or "." when the
// repository starts inside the knowledge base.
func knowledgePathspec(path string) string {
	before, _, ok := splitKnowledgePath(path)
	if !ok {
		return "."
	}
	return before + okf.KnowledgeDir
}

// gitLog prints every commit the tips reach with its parents and the knowledge
// files it added, changed or deleted.
func gitLog(repos []*checkout, tips, pathspecs []string) ([]byte, error) {
	var alternates []string
	for _, r := range repos {
		objects := filepath.Join(r.commonDir, "objects")
		if r.commonDir != repos[0].commonDir && !slices.Contains(alternates, objects) {
			alternates = append(alternates, objects)
		}
	}
	for i, objects := range alternates {
		alternates[i] = quoteAlternate(objects)
	}

	// --sparse keeps the commits that touch no knowledge file: without them the
	// parent links that parseLog follows have gaps. A --diff-filter would drop them
	// again. -m compares a merge commit with each of its parents, and
	// log.diffMerges could change what it means.
	args := []string{
		"-c", "log.showSignature=false", "-c", "log.follow=false", "-c", "log.diffMerges=separate",
		"log", "-z", "-m", "--root", "--no-renames", "--no-relative", "--no-color", "--name-status",
		"--sparse", "--topo-order", "--format=" + commitMark + "%H %ct %P",
	}
	args = append(args, tips...)
	args = append(args, "--")
	args = append(args, pathspecs...)
	cmd := exec.Command("git", args...)
	cmd.Dir = repos[0].top
	cmd.Env = append(historyEnv(os.Environ()),
		"GIT_ALTERNATE_OBJECT_DIRECTORIES="+strings.Join(alternates, string(os.PathListSeparator)),
		"GIT_LITERAL_PATHSPECS=1",
		"GIT_NO_REPLACE_OBJECTS=1",
		"GIT_NO_LAZY_FETCH=1", // a partial clone fails instead of using the network
	)
	out, err := cmd.Output()
	if err != nil {
		// git's own message is left out: it names absolute paths.
		return nil, fmt.Errorf("git log: %w", err)
	}
	return out, nil
}

// quoteAlternate quotes a path that git would otherwise split at a separator.
func quoteAlternate(path string) string {
	if !strings.ContainsRune(path, os.PathListSeparator) {
		return path
	}
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(path) + `"`
}

// historyEnv returns env without the variables that change which history git
// reads. A hook sets some of them for its own repository.
func historyEnv(env []string) []string {
	drop := []string{
		"GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY",
		"GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_NAMESPACE", "GIT_PREFIX", "GIT_SHALLOW_FILE",
		"GIT_GRAFT_FILE", "GIT_REPLACE_REF_BASE", "GIT_LITERAL_PATHSPECS", "GIT_GLOB_PATHSPECS",
		"GIT_NOGLOB_PATHSPECS", "GIT_ICASE_PATHSPECS",
	}
	return slices.DeleteFunc(slices.Clone(env), func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return slices.Contains(drop, name)
	})
}

// logCommit is one commit of the log.
type logCommit struct {
	hash    string
	parents []string
	date    time.Time
	// tracked has the wanted files that differ from a parent in being there: true
	// when the commit has the file and a parent does not, false for the reverse.
	tracked map[string]bool
}

// parseLog returns, for each tip, when the wanted paths it tracks were added: the
// time of the commit that added the file, which no parent of that commit has. A
// path that was deleted since is absent.
func parseLog(out []byte, tips []string, wanted map[string]bool) (map[string]map[string]time.Time, error) {
	commits, err := readCommits(out, wanted)
	if err != nil {
		return nil, err
	}

	// A commit's files are needed until its last child is read.
	uses := map[string]int{}
	for _, tip := range tips {
		uses[tip]++
	}
	for _, c := range commits {
		for _, p := range c.parents {
			uses[p]++
		}
	}
	files := map[string]map[string]time.Time{} // commit → path → time it was added
	// git prints children before their parents, so go backwards.
	for _, c := range slices.Backward(commits) {
		files[c.hash] = filesAt(c, files)
		for _, p := range c.parents {
			if uses[p]--; uses[p] == 0 {
				delete(files, p)
			}
		}
	}
	return files, nil
}

// filesAt returns the wanted files c tracks, given those of its parents. A file
// that c and a parent both have keeps its time. When several parents have it, the
// earliest counts, because the file has been tracked since then.
//
// The result can be a parent's own map, so neither may be changed.
func filesAt(c logCommit, files map[string]map[string]time.Time) map[string]time.Time {
	if len(c.parents) == 1 && len(c.tracked) == 0 {
		return files[c.parents[0]]
	}
	at := map[string]time.Time{}
	for _, p := range c.parents {
		for path, t := range files[p] {
			if old, ok := at[path]; !ok || t.Before(old) {
				at[path] = t
			}
		}
	}
	for path, tracked := range c.tracked {
		if !tracked {
			delete(at, path)
		} else if _, ok := at[path]; !ok {
			at[path] = c.date
		}
	}
	return at
}

// readCommits splits the output of gitLog into commits.
func readCommits(out []byte, wanted map[string]bool) ([]logCommit, error) {
	var commits []logCommit
	tokens := strings.Split(string(out), "\x00")
	for i := 0; i < len(tokens); i++ {
		token := strings.TrimPrefix(tokens[i], "\n")
		if token == "" {
			continue
		}
		if header, ok := strings.CutPrefix(token, commitMark); ok {
			fields := strings.Fields(header)
			if len(fields) < 2 {
				return nil, fmt.Errorf("%w: a commit without a date", errLogOutput)
			}
			// A merge has a header for each parent it differs from.
			if n := len(commits); n > 0 && commits[n-1].hash == fields[0] {
				continue
			}
			seconds, err := strconv.ParseInt(fields[1], 10, 64)
			if err != nil {
				return nil, fmt.Errorf("%w: %w", errLogOutput, err)
			}
			commits = append(commits, logCommit{
				hash: fields[0], parents: fields[2:], date: time.Unix(seconds, 0), tracked: map[string]bool{},
			})
			continue
		}
		// A status is followed by its path.
		i++
		if i >= len(tokens) || len(commits) == 0 {
			return nil, fmt.Errorf("%w: a status without a path or commit", errLogOutput)
		}
		if path := tokens[i]; wanted[path] && (token == "A" || token == "D") {
			commits[len(commits)-1].tracked[path] = token == "A"
		}
	}
	return commits, nil
}

// checkout is a git working tree, described without running git.
type checkout struct {
	top       string // root of the working tree
	commonDir string // git directory that all worktrees of the repository share
	tip       string // commit HEAD names; empty when there is none yet
}

// name identifies the repository in an error without its absolute path.
func (c *checkout) name() string { return strconv.Quote(filepath.Base(c.top)) }

// checkoutFinder remembers the answer for every directory it passed, so each
// repository is opened once although most entries have a directory of their own.
type checkoutFinder map[string]*checkout

// find returns the checkout dir is in, or nil. It fails when the history of that
// checkout cannot be read in full.
func (f checkoutFinder) find(dir string) (*checkout, error) {
	if c, ok := f[dir]; ok {
		return c, nil
	}
	gitDir, err := gitDirOf(dir)
	if err != nil {
		return nil, fmt.Errorf("read the git directory of %q: %w", filepath.Base(dir), errorCause(err))
	}
	var c *checkout
	if gitDir != "" {
		c, err = openCheckout(dir, gitDir)
	} else if parent := filepath.Dir(dir); parent != dir {
		c, err = f.find(parent)
	}
	if err != nil {
		return nil, err
	}
	f[dir] = c
	return c, nil
}

// gitDirOf returns the git directory of the working tree whose root is top, or ""
// when top is not such a root. In a linked worktree and a submodule `.git` is a
// file that names the directory.
func gitDirOf(top string) (string, error) {
	path := filepath.Join(top, ".git")
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		// git ignores a .git directory that is not a repository, and looks further up.
		if _, err := os.Lstat(filepath.Join(path, "HEAD")); errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}
		return path, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	target, ok := strings.CutPrefix(strings.TrimRight(string(data), "\r\n"), "gitdir: ")
	if !ok {
		return "", errors.New("the .git file names no directory")
	}
	return absoluteFrom(top, target), nil
}

func openCheckout(top, gitDir string) (*checkout, error) {
	c := &checkout{top: top, commonDir: gitDir}
	data, err := os.ReadFile(filepath.Join(gitDir, "commondir"))
	if err == nil {
		c.commonDir = absoluteFrom(gitDir, strings.TrimRight(string(data), "\r\n"))
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("read repository %s: %w", c.name(), errorCause(err))
	}

	shallow, err := os.Stat(filepath.Join(c.commonDir, "shallow"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("read repository %s: %w", c.name(), errorCause(err))
	}
	if err == nil && shallow.Size() > 0 {
		return nil, fmt.Errorf("repository %s is a shallow clone, so it does not say when an entry was recorded; run 'git fetch --unshallow' in it", c.name())
	}
	if _, err := os.Stat(filepath.Join(c.commonDir, "reftable")); err == nil {
		return nil, fmt.Errorf("repository %s stores its refs as a reftable, which is not supported", c.name())
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("read repository %s: %w", c.name(), errorCause(err))
	}
	if c.tip, err = headCommit(gitDir, c.commonDir); err != nil {
		return nil, fmt.Errorf("read HEAD of repository %s: %w", c.name(), errorCause(err))
	}
	return c, nil
}

func absoluteFrom(dir, path string) string {
	path = filepath.FromSlash(path)
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	return filepath.Join(dir, path)
}

// headCommit returns the commit HEAD names, or "" on a branch without commits.
func headCommit(gitDir, commonDir string) (string, error) {
	data, err := os.ReadFile(filepath.Join(gitDir, "HEAD"))
	if err != nil {
		return "", err
	}
	value := strings.TrimSpace(string(data))
	for range maxSymbolicRefs {
		ref, symbolic := strings.CutPrefix(value, "ref:")
		if !symbolic {
			// The value becomes an argument to git, so it must be an object name.
			if _, err := hex.DecodeString(value); err != nil || len(value) != sha1HexLen && len(value) != sha256HexLen {
				return "", errors.New("it names no commit")
			}
			return value, nil
		}
		ref = strings.TrimSpace(ref)
		if value, err = readRef(gitDir, commonDir, ref); err != nil || value == "" {
			return "", err
		}
	}
	return "", errors.New("too many symbolic refs")
}

// readRef returns the content of a ref, or "" when it does not exist.
func readRef(gitDir, commonDir, ref string) (string, error) {
	local := filepath.FromSlash(ref)
	if !strings.HasPrefix(ref, "refs/") || !filepath.IsLocal(local) {
		return "", errors.New("it names an invalid ref")
	}
	// A linked worktree keeps a few refs of its own, such as refs/bisect.
	for _, dir := range []string{gitDir, commonDir} {
		path := filepath.Join(dir, local)
		if info, err := os.Stat(path); err != nil || info.IsDir() {
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return "", err
			}
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(string(data)), nil
	}
	packed, err := os.ReadFile(filepath.Join(commonDir, "packed-refs"))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	for line := range strings.Lines(string(packed)) {
		if commit, name, ok := strings.Cut(strings.TrimSpace(line), " "); ok && name == ref {
			return commit, nil
		}
	}
	return "", nil
}
