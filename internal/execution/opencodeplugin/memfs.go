package opencodeplugin

import (
	"bytes"
	"io"
	"io/fs"
	"path"
	"sort"
	"time"
)

// memFS is a read-only in-memory fs.FS over the verified plugin tree. It
// replaces fstest.MapFS so the release CLI does not link testing/fstest
// (#4197). Every file reports mode 0600; the root and every parent directory
// of a file are synthesized with mode 0555.
const (
	memFileMode = fs.FileMode(0o600)
	memDirMode  = fs.ModeDir | 0o555
)

type memFS struct {
	files map[string][]byte
	dirs  map[string][]string // directory -> sorted child base names
}

var (
	_ fs.ReadDirFS  = memFS{}
	_ fs.ReadFileFS = memFS{}
	_ fs.StatFS     = memFS{}
)

func newMemFS(files map[string][]byte) memFS {
	m := memFS{files: make(map[string][]byte, len(files)), dirs: map[string][]string{".": nil}}
	children := map[string]map[string]bool{".": {}}
	for name, data := range files {
		m.files[name] = data
		for child := name; child != "."; {
			parent := path.Dir(child)
			if children[parent] == nil {
				children[parent] = map[string]bool{}
			}
			children[parent][path.Base(child)] = true
			child = parent
		}
	}
	for dir, set := range children {
		names := make([]string, 0, len(set))
		for n := range set {
			names = append(names, n)
		}
		sort.Strings(names)
		m.dirs[dir] = names
	}
	return m
}

func (m memFS) Open(name string) (fs.File, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrInvalid}
	}
	if data, ok := m.files[name]; ok {
		return &memFile{info: m.info(name), r: bytes.NewReader(data)}, nil
	}
	if _, ok := m.dirs[name]; ok {
		return &memDir{fsys: m, path: name, all: m.entries(name)}, nil
	}
	return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
}

func (m memFS) Stat(name string) (fs.FileInfo, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "stat", Path: name, Err: fs.ErrInvalid}
	}
	_, isFile := m.files[name]
	if _, isDir := m.dirs[name]; !isFile && !isDir {
		return nil, &fs.PathError{Op: "stat", Path: name, Err: fs.ErrNotExist}
	}
	return m.info(name), nil
}

func (m memFS) ReadFile(name string) ([]byte, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "readfile", Path: name, Err: fs.ErrInvalid}
	}
	data, ok := m.files[name]
	if !ok {
		if _, isDir := m.dirs[name]; isDir {
			return nil, &fs.PathError{Op: "readfile", Path: name, Err: fs.ErrInvalid}
		}
		return nil, &fs.PathError{Op: "readfile", Path: name, Err: fs.ErrNotExist}
	}
	return bytes.Clone(data), nil
}

func (m memFS) ReadDir(name string) ([]fs.DirEntry, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: fs.ErrInvalid}
	}
	if _, ok := m.dirs[name]; !ok {
		if _, isFile := m.files[name]; isFile {
			return nil, &fs.PathError{Op: "readdir", Path: name, Err: fs.ErrInvalid}
		}
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: fs.ErrNotExist}
	}
	return m.entries(name), nil
}

func (m memFS) entries(dir string) []fs.DirEntry {
	names := m.dirs[dir]
	out := make([]fs.DirEntry, 0, len(names))
	for _, n := range names {
		full := n
		if dir != "." {
			full = dir + "/" + n
		}
		out = append(out, fs.FileInfoToDirEntry(m.info(full)))
	}
	return out
}

func (m memFS) info(name string) memInfo {
	base := path.Base(name)
	if data, ok := m.files[name]; ok {
		return memInfo{name: base, size: int64(len(data)), mode: memFileMode}
	}
	return memInfo{name: base, mode: memDirMode}
}

type memInfo struct {
	name string
	size int64
	mode fs.FileMode
}

func (i memInfo) Name() string       { return i.name }
func (i memInfo) Size() int64        { return i.size }
func (i memInfo) Mode() fs.FileMode  { return i.mode }
func (i memInfo) ModTime() time.Time { return time.Time{} }
func (i memInfo) IsDir() bool        { return i.mode.IsDir() }
func (i memInfo) Sys() any           { return nil }

type memFile struct {
	info memInfo
	r    *bytes.Reader
}

func (f *memFile) Stat() (fs.FileInfo, error)                { return f.info, nil }
func (f *memFile) Read(b []byte) (int, error)                { return f.r.Read(b) }
func (f *memFile) ReadAt(b []byte, off int64) (int, error)   { return f.r.ReadAt(b, off) }
func (f *memFile) Seek(off int64, whence int) (int64, error) { return f.r.Seek(off, whence) }
func (f *memFile) Close() error                              { return nil }

type memDir struct {
	fsys   memFS
	path   string
	all    []fs.DirEntry
	offset int
}

func (d *memDir) Stat() (fs.FileInfo, error) { return d.fsys.info(d.path), nil }
func (d *memDir) Close() error               { return nil }
func (d *memDir) Read([]byte) (int, error) {
	return 0, &fs.PathError{Op: "read", Path: d.path, Err: fs.ErrInvalid}
}

func (d *memDir) ReadDir(n int) ([]fs.DirEntry, error) {
	rest := d.all[d.offset:]
	if n <= 0 {
		d.offset = len(d.all)
		return rest, nil
	}
	if len(rest) == 0 {
		return nil, io.EOF
	}
	if n > len(rest) {
		n = len(rest)
	}
	d.offset += n
	return rest[:n], nil
}
