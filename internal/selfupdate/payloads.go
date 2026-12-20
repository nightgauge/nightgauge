package selfupdate

// The files a release ships beside the binary (#3383): the OpenCode plugin
// tree and the git pre-push hook. The binary pins their digests, so an update
// that replaced only the binary would leave it refusing both. They are
// staged, swapped and rolled back with it.
//
// No file the archive does not own is removed. The one exception is a file of
// the previous archive that the new one dropped, recognized by the running
// build's own pin: when the installed entry's digest is exactly that pin,
// every file in it came from that archive.

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nightgauge/nightgauge/internal/shippedfiles"
)

// PayloadPin is the digest the running build pins for one shipped entry.
type PayloadPin struct {
	Name   string
	SHA256 string
}

// payloadFile is one shipped file from the archive, by slash path.
type payloadFile struct {
	path string
	data []byte
	mode os.FileMode
}

// isPayload reports whether an archive path is a shipped entry's file.
func isPayload(name string) bool {
	return name == shippedfiles.PrePushHook || strings.HasPrefix(name, shippedfiles.OpenCodePlugin+"/")
}

// safeEntryName reports whether an archive entry's name stays inside the
// directory it is unpacked to.
func safeEntryName(name string) bool {
	if name == "" || strings.HasPrefix(name, "/") || strings.ContainsAny(name, "\\\x00") {
		return false
	}
	if len(name) >= 2 && name[1] == ':' { // a drive letter
		return false
	}
	return !slices.Contains(strings.Split(name, "/"), "..")
}

type payloadMove struct {
	dest string
	// saved is the file set aside, "" when dest did not exist.
	saved string
	// placed is false for a file that was only removed.
	placed bool
}

// payloadSwap replaces the shipped entries under root and can undo it. What it
// sets aside lives outside the entries: a stray file inside the plugin tree
// would change the digest the binary checks.
type payloadSwap struct {
	root   string
	work   string
	files  []payloadFile
	staged []string
	stale  []string

	moves   []payloadMove
	created []string
}

// stagePayloads writes files to a work directory under root. Nothing in the
// installed entries changes until apply.
func stagePayloads(root string, files []payloadFile, pins []PayloadPin) (_ *payloadSwap, err error) {
	s := &payloadSwap{root: root, files: files}
	if len(files) == 0 {
		return s, nil
	}
	for _, f := range files {
		if !isPayload(f.path) || !safeEntryName(f.path) || path.Clean(f.path) != f.path {
			return nil, fmt.Errorf("the archive's %q is not a shipped file", f.path)
		}
		if err := refuseLinkedPath(root, f.path); err != nil {
			return nil, err
		}
	}
	if s.work, err = os.MkdirTemp(root, ".nightgauge-update-files-"); err != nil {
		return nil, fmt.Errorf("stage the shipped files: %w", err)
	}
	defer func() {
		if err != nil {
			s.discard()
		}
	}()
	for i, f := range files {
		staged := filepath.Join(s.work, fmt.Sprintf("new-%d", i))
		if err := os.WriteFile(staged, f.data, f.mode); err != nil {
			return nil, fmt.Errorf("stage %s: %w", f.path, err)
		}
		if err := os.Chmod(staged, f.mode); err != nil {
			return nil, fmt.Errorf("stage %s: %w", f.path, err)
		}
		s.staged = append(s.staged, staged)
	}
	if s.stale, err = staleFiles(root, files, pins); err != nil {
		return nil, err
	}
	return s, nil
}

// staleFiles lists the previous archive's files that the new one drops.
func staleFiles(root string, files []payloadFile, pins []PayloadPin) ([]string, error) {
	var stale []string
	for _, pin := range pins {
		if pin.Name != shippedfiles.OpenCodePlugin || pin.SHA256 == "" {
			continue
		}
		prefix := pin.Name + "/"
		// An archive without the entry drops nothing from it.
		if !slices.ContainsFunc(files, func(f payloadFile) bool { return strings.HasPrefix(f.path, prefix) }) {
			continue
		}
		dir := filepath.Join(root, filepath.FromSlash(pin.Name))
		got, err := shippedfiles.Digest(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read the installed %s: %w", pin.Name, err)
		}
		if got != pin.SHA256 {
			continue // not exactly the previous archive's: own nothing in it
		}
		err = fs.WalkDir(os.DirFS(dir), ".", func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			rel := prefix + p
			if !slices.ContainsFunc(files, func(f payloadFile) bool { return f.path == rel }) {
				stale = append(stale, rel)
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("list the installed %s: %w", pin.Name, err)
		}
	}
	return stale, nil
}

// refuseLinkedPath refuses a destination that leaves root through a symlink,
// or that is not a regular file.
func refuseLinkedPath(root, rel string) error {
	parts := strings.Split(rel, "/")
	cur := root
	for i, part := range parts {
		cur = filepath.Join(cur, part)
		fi, err := os.Lstat(cur)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("check %s: %w", cur, err)
		}
		last := i == len(parts)-1
		if (last && !fi.Mode().IsRegular()) || (!last && !fi.IsDir()) {
			return fmt.Errorf("refusing to replace %s: it is a link or not the kind of file the release ships", cur)
		}
	}
	return nil
}

// apply swaps the staged files in. On an error the caller rolls back.
func (s *payloadSwap) apply() error {
	for i, f := range s.files {
		dest := filepath.Join(s.root, filepath.FromSlash(f.path))
		if err := s.mkdirs(path.Dir(f.path)); err != nil {
			return err
		}
		m := payloadMove{dest: dest}
		if _, err := os.Lstat(dest); err == nil {
			m.saved = filepath.Join(s.work, fmt.Sprintf("old-%d", len(s.moves)))
			if err := os.Rename(dest, m.saved); err != nil {
				return fmt.Errorf("set %s aside: %w", dest, err)
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("check %s: %w", dest, err)
		}
		s.moves = append(s.moves, m)
		if err := os.Rename(s.staged[i], dest); err != nil {
			return fmt.Errorf("move %s into place: %w", dest, err)
		}
		s.moves[len(s.moves)-1].placed = true
	}
	for _, rel := range s.stale {
		dest := filepath.Join(s.root, filepath.FromSlash(rel))
		saved := filepath.Join(s.work, fmt.Sprintf("old-%d", len(s.moves)))
		if err := os.Rename(dest, saved); err != nil {
			return fmt.Errorf("set %s aside: %w", dest, err)
		}
		s.moves = append(s.moves, payloadMove{dest: dest, saved: saved})
	}
	return nil
}

func (s *payloadSwap) mkdirs(rel string) error {
	cur := s.root
	for _, part := range strings.Split(rel, "/") {
		cur = filepath.Join(cur, part)
		err := os.Mkdir(cur, 0o755)
		if err == nil {
			s.created = append(s.created, cur)
		} else if !errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("create %s: %w", cur, err)
		}
	}
	return nil
}

// rollback puts everything back. After an error the work directory stays: it
// holds the files that could not be restored.
func (s *payloadSwap) rollback() error {
	var errs []error
	for i := len(s.moves) - 1; i >= 0; i-- {
		m := s.moves[i]
		if m.placed {
			if err := os.Remove(m.dest); err != nil {
				errs = append(errs, err)
				continue
			}
		}
		if m.saved != "" {
			if err := os.Rename(m.saved, m.dest); err != nil {
				errs = append(errs, err)
			}
		}
	}
	s.moves = nil
	if len(errs) > 0 {
		return fmt.Errorf("restore the shipped files (the previous ones are in %s): %w", s.work, errors.Join(errs...))
	}
	for i := len(s.created) - 1; i >= 0; i-- {
		_ = os.Remove(s.created[i]) // only succeeds when empty
	}
	s.discard()
	return nil
}

// commit drops what was set aside. A leftover is clutter, not a fault.
func (s *payloadSwap) commit() {
	s.moves = nil
	s.discard()
}

func (s *payloadSwap) discard() {
	if s.work != "" {
		_ = os.RemoveAll(s.work)
	}
}
