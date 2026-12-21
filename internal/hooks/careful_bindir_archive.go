package hooks

import (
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
// The header walk is the package-local tarLister (#4279).
func tarMembers(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return tarMembersFrom(f)
}

// tarMembersFrom is tarMembers over an open stream.
func tarMembersFrom(f io.Reader) ([]string, error) {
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
	tl := newTarLister(lr)
	tl.insecure = godebugSetting("tarinsecurepath") == "0"
	var names []string
	for {
		name, link, err := tl.next()
		if lr.N <= 0 {
			return nil, errArchiveTooBig
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if link {
			return nil, errArchiveLink
		}
		names = append(names, name)
		if len(names) > archiveMaxMembers {
			return nil, errArchiveTooBig
		}
	}
	if len(names) == 0 {
		// An unknown format (xz, zstd) can read as an empty archive.
		return nil, errors.New("no tar members read")
	}
	return names, nil
}

// zipMembers returns the member names of a zip archive, read by the
// package-local listZip (#4279).
func zipMembers(path string) ([]string, error) {
	if fi, err := os.Stat(path); err != nil {
		return nil, err
	} else if fi.Size() > archiveMaxBytes {
		return nil, errArchiveTooBig
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	return zipMembersAt(f, fi.Size())
}

// zipMembersAt is zipMembers over an open archive of the given size.
func zipMembersAt(f io.ReaderAt, size int64) ([]string, error) {
	insecure := godebugSetting("zipinsecurepath") == "0"
	entries, count, err := listZip(f, size, archiveMaxMembers, insecure)
	if err != nil {
		return nil, err
	}
	if count > archiveMaxMembers {
		return nil, errArchiveTooBig
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.symlink {
			return nil, errArchiveLink
		}
		names = append(names, e.name)
	}
	return names, nil
}

// godebugSetting returns the value of one GODEBUG setting, the last one
// given winning, as the runtime parses it. The listers read
// tarinsecurepath and zipinsecurepath through it, where archive/tar and
// archive/zip read them through internal/godebug; this module's go.mod sets
// no //go:debug default for either.
func godebugSetting(name string) string {
	s := os.Getenv("GODEBUG")
	for s != "" {
		seg := s
		if i := strings.LastIndexByte(s, ','); i >= 0 {
			seg, s = s[i+1:], s[:i]
		} else {
			s = ""
		}
		if k, v, ok := strings.Cut(seg, "="); ok && k == name {
			v, _, _ = strings.Cut(v, "#")
			return v
		}
	}
	return ""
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
		// by the lister.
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
