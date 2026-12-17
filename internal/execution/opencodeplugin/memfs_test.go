package opencodeplugin

import (
	"errors"
	"io/fs"
	"sort"
	"testing"
	"testing/fstest"
)

func TestMemFSPassesTestFS(t *testing.T) {
	files := map[string][]byte{
		"index.js":            []byte("a"),
		"nightgauge.js":       []byte("bb"),
		"nightgauge/gates.js": []byte("ccc"),
		"deep/x/y/z.txt":      {},
	}
	fsys := newMemFS(files)
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	if err := fstest.TestFS(fsys, names...); err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		fi, err := fs.Stat(fsys, n)
		if err != nil {
			t.Errorf("%s: %v", n, err)
		} else if fi.Mode() != 0o600 {
			t.Errorf("%s: mode=%v, want 0600 file", n, fi.Mode())
		}
	}
	for _, d := range []string{".", "nightgauge", "deep", "deep/x", "deep/x/y"} {
		if fi, err := fs.Stat(fsys, d); err != nil || !fi.IsDir() {
			t.Errorf("%s: want dir, err=%v", d, err)
		}
	}
	b, err := fs.ReadFile(fsys, "nightgauge.js")
	if err != nil {
		t.Fatal(err)
	}
	b[0] = 'X'
	if again, _ := fs.ReadFile(fsys, "nightgauge.js"); string(again) != "bb" {
		t.Errorf("ReadFile returned shared bytes: %q", again)
	}
	errCases := []struct {
		name string
		call func() error
		want error
	}{
		{"Open missing", func() error { _, e := fsys.Open("missing"); return e }, fs.ErrNotExist},
		{"Open invalid", func() error { _, e := fsys.Open("../x"); return e }, fs.ErrInvalid},
		{"Stat missing", func() error { _, e := fsys.Stat("missing"); return e }, fs.ErrNotExist},
		{"Stat invalid", func() error { _, e := fsys.Stat("/x"); return e }, fs.ErrInvalid},
		{"ReadFile dir", func() error { _, e := fsys.ReadFile("deep"); return e }, fs.ErrInvalid},
		{"ReadFile missing", func() error { _, e := fsys.ReadFile("nope"); return e }, fs.ErrNotExist},
		{"ReadDir file", func() error { _, e := fsys.ReadDir("index.js"); return e }, fs.ErrInvalid},
		{"ReadDir missing", func() error { _, e := fsys.ReadDir("nope"); return e }, fs.ErrNotExist},
		{"ReadDir invalid", func() error { _, e := fsys.ReadDir("a/../b"); return e }, fs.ErrInvalid},
		{"dir Read", func() error {
			d, e := fsys.Open("deep")
			if e != nil {
				return e
			}
			_, e = d.Read(make([]byte, 1))
			return e
		}, fs.ErrInvalid},
	}
	for _, c := range errCases {
		if err := c.call(); !errors.Is(err, c.want) {
			t.Errorf("%s: err=%v, want %v", c.name, err, c.want)
		}
	}
}

func TestFilesPassesTestFS(t *testing.T) {
	fsys, err := Files()
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	if err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			names = append(names, p)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if len(names) == 0 {
		t.Fatal("no files")
	}
	if err := fstest.TestFS(fsys, names...); err != nil {
		t.Fatal(err)
	}
}
