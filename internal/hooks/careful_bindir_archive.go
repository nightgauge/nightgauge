package hooks

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"compress/bzip2"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Archive inspection for the `tar -P` and `unzip -:` extracts (#3877). Both
// keep member names that leave the extract directory, so the write targets are
// the members themselves. An archive that cannot be inspected fails closed.

const (
	archiveMaxMembers = 10000
	archiveMaxBytes   = 256 << 20
)

var (
	errArchiveTooBig = errors.New("archive exceeds the inspection caps")
	// A link member can point a later member's path into binDir after the
	// link is extracted, which a name check cannot see.
	errArchiveLink = errors.New("archive holds a link member")
)

// tarMembers returns the member names of a plain, gzip or bzip2 tar archive.
func tarMembers(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	br := bufio.NewReader(f)
	magic, _ := br.Peek(3)
	var r io.Reader = br
	switch {
	case bytes.HasPrefix(magic, []byte{0x1f, 0x8b}):
		gz, err := gzip.NewReader(br)
		if err != nil {
			return nil, err
		}
		defer gz.Close()
		r = gz
	case bytes.HasPrefix(magic, []byte("BZh")):
		r = bzip2.NewReader(br)
	}
	lr := &io.LimitedReader{R: r, N: archiveMaxBytes + 1}
	tr := tar.NewReader(lr)
	var names []string
	for {
		h, err := tr.Next()
		if lr.N <= 0 {
			return nil, errArchiveTooBig
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if h.Typeflag == tar.TypeSymlink || h.Typeflag == tar.TypeLink {
			return nil, errArchiveLink
		}
		names = append(names, h.Name)
		if len(names) > archiveMaxMembers {
			return nil, errArchiveTooBig
		}
	}
	if len(names) == 0 {
		// tar.Reader reads an unknown format (xz, zstd) as an empty archive.
		return nil, errors.New("no tar members read")
	}
	return names, nil
}

// zipMembers returns the member names of a zip archive.
func zipMembers(path string) ([]string, error) {
	if fi, err := os.Stat(path); err != nil {
		return nil, err
	} else if fi.Size() > archiveMaxBytes {
		return nil, errArchiveTooBig
	}
	zr, err := zip.OpenReader(path)
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	if len(zr.File) > archiveMaxMembers {
		return nil, errArchiveTooBig
	}
	names := make([]string, 0, len(zr.File))
	for _, f := range zr.File {
		if f.Mode()&os.ModeSymlink != 0 {
			return nil, errArchiveLink
		}
		names = append(names, f.Name)
	}
	return names, nil
}

// archivePath resolves an archive operand to an absolute path, or "" when it
// cannot be inspected (unresolved, stdin, relative to an unknown cwd).
func (e *binDirEval) archivePath(a shVal) string {
	if !a.ok || a.val == "" || a.val == "-" {
		return ""
	}
	if filepath.IsAbs(a.val) {
		return a.val
	}
	if !e.cwdOK {
		return ""
	}
	return filepath.Join(e.cwd, a.val)
}

// memberTargets checks each archive member joined to the extract directory
// base. Leading slashes are stripped when stripRoot (unzip never writes to the
// root); otherwise an absolute member is checked as-is.
func (e *binDirEval) memberTargets(verb string, base shVal, names []string, stripRoot bool) bool {
	for _, n := range names {
		if stripRoot {
			n = strings.TrimLeft(n, "/")
		}
		t := shVal{val: n, ok: true}
		if !filepath.IsAbs(n) {
			t = shVal{val: filepath.Join(base.val, n), ok: base.ok, tainted: base.tainted}
		}
		if e.checkTarget(verb, t) {
			return true
		}
	}
	return false
}

// tarAbsolute applies the `tar -P` extract check: absolute member operands,
// then every archive member.
func (e *binDirEval) tarAbsolute(o tarOpts) bool {
	const verb = "tar -P"
	if o.rewrite {
		// --transform/--xform renames members, so their archived names do not
		// say where they land.
		return e.deny(verb, "an archive extracted with --transform (member names rewritten)")
	}
	if o.ignoreZeros {
		// Members after an end-of-archive block are read by tar -i but not
		// by archive/tar.
		return e.deny(verb, "an archive read with --ignore-zeros (cannot be inspected)")
	}
	for _, op := range o.operands {
		if !op.ok || filepath.IsAbs(op.val) {
			if e.checkTarget(verb, op) {
				return true
			}
		}
	}
	if len(o.archive) == 0 {
		return e.deny(verb, "an archive read from stdin (cannot be inspected)")
	}
	for _, a := range o.archive {
		p := e.archivePath(a)
		if p == "" {
			return e.deny(verb, "an archive that cannot be inspected")
		}
		names, err := tarMembers(p)
		if err != nil {
			return e.deny(verb, "members of "+p+" (cannot be inspected: "+err.Error()+")")
		}
		if e.memberTargets(verb, o.base(), names, false) {
			return true
		}
	}
	return false
}

// unzipDotDot applies the `unzip -:` extract check over every member.
func (e *binDirEval) unzipDotDot(o unzipOpts) bool {
	const verb = "unzip -:"
	p := e.archivePath(o.archive)
	if p == "" {
		return e.deny(verb, "an archive that cannot be inspected")
	}
	names, err := zipMembers(p)
	if err != nil {
		return e.deny(verb, "members of "+p+" (cannot be inspected: "+err.Error()+")")
	}
	// Info-ZIP unzip turns `\` into `/` in names from FAT/NTFS hosts, so
	// `..\..\bin\gh` escapes; check both forms (#3883).
	for _, n := range names {
		if strings.Contains(n, `\`) {
			names = append(names, strings.ReplaceAll(n, `\`, "/"))
		}
	}
	return e.memberTargets(verb, o.base(), names, true)
}
