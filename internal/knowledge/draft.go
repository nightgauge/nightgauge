package knowledge

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nightgauge/nightgauge/internal/layout"
)

// draftsDir holds the saved drafts inside the clone's pipeline state
// directory: knowledge-drafts/<N>/<generation>/<features|epics>/<dir>/<file>.
const draftsDir = "knowledge-drafts"

// draftFile is one untracked file of a draft. rel is relative to
// .nightgauge/knowledge and native: features/<N>-<slug>/PRD.md.
type draftFile struct {
	rel  string
	data []byte
	mod  time.Time
}

// CarryDraft moves the knowledge draft of an issue from the primary checkout
// into the run's worktree (#4393). The draft is the untracked regular files in
// the issue's directories, found by number: titles change.
//
// It saves the draft as a new generation in the clone's pipeline state
// directory, copies the saved generations into the worktree, newest first and
// without overwriting, and only then removes the originals. A retry in a new
// worktree finds no original and is served from the saved copies.
//
// On error every original without a saved copy is still in place.
func CarryDraft(primaryRoot, worktreeRoot string, issueNumber int) error {
	if issueNumber <= 0 {
		return fmt.Errorf("invalid issue number %d", issueNumber)
	}
	// In one and the same checkout the copy would be the original.
	primaryInfo, err := os.Stat(primaryRoot)
	if err != nil {
		return fmt.Errorf("primary checkout: %w", err)
	}
	worktreeInfo, err := os.Stat(worktreeRoot)
	if err != nil {
		return fmt.Errorf("run worktree: %w", err)
	}
	if os.SameFile(primaryInfo, worktreeInfo) {
		return nil
	}

	primary, err := os.OpenRoot(primaryRoot)
	if err != nil {
		return fmt.Errorf("open primary checkout: %w", err)
	}
	defer primary.Close()
	draft, err := findDraft(primary, issueNumber)
	if err != nil {
		return fmt.Errorf("find draft: %w", err)
	}

	stateDir, err := layout.PipelineStateDir(primaryRoot)
	if err != nil {
		return fmt.Errorf("locate saved drafts: %w", err)
	}
	if len(draft) > 0 {
		if err := saveDraft(stateDir, issueNumber, draft); err != nil {
			return fmt.Errorf("save draft: %w", err)
		}
	}
	if err := copySavedDrafts(stateDir, worktreeRoot, issueNumber, len(draft) > 0); err != nil {
		return fmt.Errorf("copy draft into the run's worktree: %w", err)
	}
	if err := removeDraft(primary, draft); err != nil {
		return fmt.Errorf("remove draft from the primary checkout: %w", err)
	}
	return nil
}

// findDraft reads the untracked regular files of the issue. Ignored files
// count: they are untracked too, and the primary checkout's branch may lack
// the opt-in that the run's branch has.
func findDraft(primary *os.Root, issueNumber int) ([]draftFile, error) {
	args := []string{"ls-files", "--others", "-z", "--"}
	for _, category := range issueCategories {
		args = append(args, fmt.Sprintf(":(glob)%s/%s/%d-*/**", filepath.ToSlash(knowledgeRel), category, issueNumber))
	}
	cmd := exec.Command("git", args...)
	cmd.Dir = primary.Name()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git ls-files: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	var draft []draftFile
	for _, name := range strings.Split(string(out), "\x00") {
		if name == "" {
			continue
		}
		path := filepath.FromSlash(name)
		info, err := primary.Lstat(path)
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			continue
		}
		data, err := primary.ReadFile(path)
		if err != nil {
			return nil, err
		}
		rel, err := filepath.Rel(knowledgeRel, path)
		if err != nil {
			return nil, err
		}
		draft = append(draft, draftFile{rel: rel, data: data, mod: info.ModTime()})
	}
	return draft, nil
}

// saveDraft writes the draft as a new generation. It is written under a
// temporary name and renamed, so a generation is complete or absent, and an
// earlier one is never touched.
func saveDraft(stateDir string, issueNumber int, draft []draftFile) error {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return err
	}
	state, err := os.OpenRoot(stateDir)
	if err != nil {
		return err
	}
	defer state.Close()
	issueDir := filepath.Join(draftsDir, strconv.Itoa(issueNumber))
	if err := state.MkdirAll(issueDir, 0o700); err != nil {
		return err
	}
	generations, err := savedGenerations(filepath.Join(stateDir, issueDir))
	if err != nil {
		return err
	}
	next := 1
	if len(generations) > 0 {
		next = generations[0] + 1
	}

	tmp := filepath.Join(issueDir, ".tmp-"+rand.Text())
	defer func() { _ = state.RemoveAll(tmp) }() // gone already after the rename
	for _, f := range draft {
		path := filepath.Join(tmp, f.rel)
		if err := state.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return err
		}
		if err := createFile(state, path, f.data, 0o600); err != nil {
			return err
		}
		// The modification time helps decide which of two directories is current.
		if err := state.Chtimes(path, f.mod, f.mod); err != nil {
			return err
		}
	}
	return state.Rename(tmp, filepath.Join(issueDir, strconv.Itoa(next)))
}

// savedGenerations lists the complete generations in dir, newest first.
func savedGenerations(dir string) ([]int, error) {
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	var generations []int
	for _, e := range entries {
		if n, err := strconv.Atoi(e.Name()); err == nil && n > 0 && e.IsDir() {
			generations = append(generations, n)
		}
	}
	slices.Sort(generations)
	slices.Reverse(generations)
	return generations, nil
}

// copySavedDrafts fills the worktree's one directory for the issue from the
// saved generations. A file that exists is kept, so the newest copy of a file
// wins and the run's own work is never replaced. newDraft says the newest
// generation was saved just now: a file of it that is not used is logged.
func copySavedDrafts(stateDir, worktreeRoot string, issueNumber int, newDraft bool) error {
	saved := filepath.Join(stateDir, draftsDir, strconv.Itoa(issueNumber))
	generations, err := savedGenerations(saved)
	if err != nil || len(generations) == 0 {
		return err
	}
	var sources []string
	newest := 0 // number of sources in the newest generation
	for i, n := range generations {
		dirs, err := draftDirs(filepath.Join(saved, strconv.Itoa(n)))
		if err != nil {
			return err
		}
		sources = append(sources, dirs...)
		if i == 0 {
			newest = len(dirs)
		}
	}
	if len(sources) == 0 {
		return nil
	}

	worktree, err := os.OpenRoot(worktreeRoot)
	if err != nil {
		return err
	}
	defer worktree.Close()
	existing, err := findIssueDir(worktreeRoot, issueNumber)
	if err != nil {
		return err
	}
	// pr-create commits features/ only, so an epics/ draft goes there too.
	target := filepath.Join(knowledgeRel, issueCategories[0], filepath.Base(sources[0]))
	if existing != "" {
		if target, err = filepath.Rel(worktreeRoot, existing); err != nil {
			return err
		}
	}

	var errs []error
	for i, source := range sources {
		errs = append(errs, filepath.WalkDir(source, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !d.Type().IsRegular() {
				return nil
			}
			rel, err := filepath.Rel(source, path)
			if err != nil {
				return err
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			dest := filepath.Join(target, rel)
			if err := worktree.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
				return err
			}
			err = createFile(worktree, dest, data, 0o644)
			if !errors.Is(err, fs.ErrExist) {
				return err
			}
			if newDraft && i < newest {
				kept, err := worktree.ReadFile(dest)
				if err != nil {
					log.Printf("#%d: knowledge draft file %s not used: %v", issueNumber, path, err)
				} else if !bytes.Equal(kept, data) {
					log.Printf("#%d: knowledge draft file %s not used: the run's worktree already has %s",
						issueNumber, path, dest)
				}
			}
			return nil
		}))
	}
	if err := errors.Join(errs...); err != nil {
		// An empty directory would stop the scaffold from writing its templates.
		_ = worktree.Remove(target)
		return err
	}
	return nil
}

// draftDirs lists the issue directories of one saved generation, freshest
// first by the rule resolveIssueDir uses.
func draftDirs(generation string) ([]string, error) {
	type candidate struct {
		dir   string
		fresh freshness
	}
	var found []candidate
	for _, category := range issueCategories {
		entries, err := os.ReadDir(filepath.Join(generation, category))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		for _, e := range entries {
			if e.IsDir() {
				dir := filepath.Join(generation, category, e.Name())
				found = append(found, candidate{dir, dirFreshness(dir)})
			}
		}
	}
	slices.SortStableFunc(found, func(a, b candidate) int { return b.fresh.compare(a.fresh) })
	dirs := make([]string, len(found))
	for i, c := range found {
		dirs[i] = c.dir
	}
	return dirs, nil
}

// createFile writes a new file and fails with fs.ErrExist when path exists. A
// file it could not write completely is removed.
func createFile(root *os.Root, path string, data []byte, perm fs.FileMode) error {
	f, err := root.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	_, writeErr := f.Write(data)
	if err := errors.Join(writeErr, f.Sync(), f.Close()); err != nil {
		_ = root.Remove(path)
		return err
	}
	return nil
}

// removeDraft deletes the saved originals and the directories that leaves
// empty, up to the issue's own. A file edited since it was saved is kept.
func removeDraft(primary *os.Root, draft []draftFile) error {
	var errs []error
	for _, f := range draft {
		path := filepath.Join(knowledgeRel, f.rel)
		now, err := primary.ReadFile(path)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if !bytes.Equal(now, f.data) {
			errs = append(errs, fmt.Errorf("%s changed during pickup and was kept", path))
			continue
		}
		if err := primary.Remove(path); err != nil {
			errs = append(errs, err)
			continue
		}
		// Stops below the category directory (features/, epics/).
		for dir := filepath.Dir(path); filepath.Dir(filepath.Dir(dir)) != filepath.Dir(knowledgeRel); dir = filepath.Dir(dir) {
			if primary.Remove(dir) != nil {
				break // not empty
			}
		}
	}
	return errors.Join(errs...)
}
