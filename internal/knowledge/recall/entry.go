package recall

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/nightgauge/nightgauge/internal/knowledge"
	"github.com/nightgauge/nightgauge/internal/knowledge/okf"
)

var (
	// ErrNoEntry means the id names no knowledge entry.
	ErrNoEntry = errors.New("no such knowledge entry")
	// ErrOutsideKnowledgeBase means the id names a file that is in none of the
	// knowledge bases recall reads.
	ErrOutsideKnowledgeBase = errors.New("outside the knowledge base")
)

// Entry is a knowledge entry found by its id.
type Entry struct {
	// ID identifies the entry; see entryID.
	ID string
	// Path is the absolute path of the file.
	Path string
	// RelPath is the slash path relative to the checkout, which knowledge events
	// record.
	RelPath string
}

// entryID is the id of the entry at relPath, a path relative to the checkout
// whose knowledge base is read. An entry of that knowledge base has the path
// relative to the knowledge root, the id `knowledge observe` prints. Any other
// entry, a sibling's or a shared one seen from a worktree, keeps relPath. Both
// use slashes.
func entryID(relPath string) string {
	slash := filepath.ToSlash(relPath)
	if own, ok := strings.CutPrefix(slash, okf.KnowledgeDir+"/"); ok {
		return own
	}
	return slash
}

// entryResolver finds entries by id for one checkout. It is built once, because
// finding the siblings reads their directories.
type entryResolver struct {
	workdir string // absolute
	ownRoot string
	roots   []string // every knowledge root an entry may be in, symlinks evaluated
	scanErr error    // why the siblings are not in roots
}

func newEntryResolver(workdir string) (*entryResolver, error) {
	abs, err := filepath.Abs(workdir)
	if err != nil {
		return nil, err
	}
	shared := knowledge.SharedRoot(abs)
	r := &entryResolver{workdir: abs, ownRoot: okf.KnowledgeRoot(abs)}
	r.addRoot(r.ownRoot)
	if shared != abs {
		r.addRoot(okf.KnowledgeRoot(shared))
	}
	// Only the directories are needed, so one entry per sibling is enough.
	siblings, err := knowledge.ScanCrossRepoKnowledge(shared, 1)
	r.scanErr = err
	for _, s := range siblings {
		r.addRoot(filepath.Join(shared, s.Path))
	}
	return r, nil
}

// addRoot evaluates symlinks once per root, because contains runs for every
// matching entry. A root that does not exist holds no entry.
func (r *entryResolver) addRoot(root string) {
	if real, err := filepath.EvalSymlinks(root); err == nil {
		r.roots = append(r.roots, real)
	}
}

// ResolveEntry finds the entry id names. An id is relative to the knowledge root
// of workdir or to workdir itself, in that order, and one that starts with ".."
// only to workdir; an absolute path is used as it is.
//
// The file must be an entry inside the knowledge base of workdir, the shared
// checkout or a sibling repository, after symlinks are evaluated. Unlike
// okf.ResolveEntryPath it therefore reaches every location recall reads.
func ResolveEntry(workdir, id string) (Entry, error) {
	r, err := newEntryResolver(workdir)
	if err != nil {
		return Entry{}, err
	}
	return r.resolve(id)
}

func (r *entryResolver) resolve(id string) (Entry, error) {
	if strings.TrimSpace(id) == "" {
		return Entry{}, fmt.Errorf("%q: %w", id, ErrNoEntry)
	}
	local := filepath.FromSlash(id)
	var candidates []string
	switch {
	case filepath.IsAbs(local):
		candidates = []string{filepath.Clean(local)}
	case filepath.IsLocal(local):
		candidates = []string{filepath.Join(r.ownRoot, local), filepath.Join(r.workdir, local)}
	default:
		// Only an id relative to the checkout climbs with "..". Joined to the
		// knowledge root, ../../.nightgauge/knowledge/a.md would name this
		// checkout's own a.md instead of the main checkout's.
		candidates = []string{filepath.Join(r.workdir, local)}
	}

	outside := false
	var unreadable error
	for _, path := range candidates {
		info, err := os.Stat(path)
		real := ""
		if err == nil {
			real, err = filepath.EvalSymlinks(path)
		}
		if err != nil {
			if unreadable == nil && !errors.Is(err, fs.ErrNotExist) {
				unreadable = err
			}
			continue
		}
		if !r.contains(real) {
			outside = true
			continue
		}
		if !info.Mode().IsRegular() || !isEntryName(path) || !isEntryName(real) {
			continue
		}
		rel := r.relPath(path)
		return Entry{ID: entryID(rel), Path: path, RelPath: rel}, nil
	}
	if outside {
		if r.scanErr != nil {
			return Entry{}, fmt.Errorf("%q: %w (sibling repositories are unknown: %v)", id, ErrOutsideKnowledgeBase, errorCause(r.scanErr))
		}
		return Entry{}, fmt.Errorf("%q: %w", id, ErrOutsideKnowledgeBase)
	}
	if unreadable != nil {
		return Entry{}, fmt.Errorf("%q: %w (%v)", id, ErrNoEntry, errorCause(unreadable))
	}
	return Entry{}, fmt.Errorf("%q: %w", id, ErrNoEntry)
}

// errorCause drops the path a file error names: it is absolute, and holds the
// user's name.
func errorCause(err error) error {
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		return pathErr.Err
	}
	return err
}

// contains reports whether real, a path without symlinks, is in a knowledge root.
func (r *entryResolver) contains(real string) bool {
	for _, root := range r.roots {
		if rel, err := filepath.Rel(root, real); err == nil && filepath.IsLocal(rel) {
			return true
		}
	}
	return false
}

// isEntryName reports whether path is Markdown and not reserved for navigation.
func isEntryName(path string) bool {
	name := filepath.Base(path)
	return strings.HasSuffix(name, ".md") && !okf.IsReservedEntry(name)
}

// relPath is the slash path of path relative to the checkout. An absolute path
// spelled through a symlink (/var for /private/var) still names an own entry.
func (r *entryResolver) relPath(path string) string {
	rel, err := filepath.Rel(r.workdir, path)
	if err == nil && filepath.IsLocal(rel) {
		return filepath.ToSlash(rel)
	}
	if own, cerr := okf.ContainedPath(path, r.ownRoot); cerr == nil {
		return okf.KnowledgeDir + "/" + own
	}
	if err != nil {
		return filepath.ToSlash(path)
	}
	return filepath.ToSlash(rel)
}

// Read returns the entry's content.
func (e Entry) Read() (string, error) {
	data, err := os.ReadFile(e.Path)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", e.ID, errorCause(err))
	}
	return string(data), nil
}
