package hooks

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"fmt"
	"io/fs"
	"math/rand"
	"reflect"
	"testing"
)

// Differential tests for the package-local zip lister (#4279). archive/zip
// is the oracle: zipOracle is the body zipMembers had before #4279, after its
// size check. When the oracle errors the lister must error; when it succeeds
// the lister must return the same names in the same order. The zip lister has
// no fail-closed divergences, so any difference fails, under the default
// GODEBUG and under zipinsecurepath=0 (TestArchiveListersInsecurePath).

func zipOracle(b []byte) ([]string, error) {
	zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		return nil, err
	}
	if len(zr.File) > archiveMaxMembers {
		return nil, errArchiveTooBig
	}
	names := make([]string, 0, len(zr.File))
	for _, f := range zr.File {
		if f.Mode()&fs.ModeSymlink != 0 {
			return nil, errArchiveLink
		}
		names = append(names, f.Name)
	}
	return names, nil
}

func checkZipRelation(t *testing.T, b []byte) {
	t.Helper()
	want, werr := zipOracle(b)
	got, gerr := zipMembersAt(bytes.NewReader(b), int64(len(b)))
	switch {
	case werr != nil && gerr == nil:
		t.Fatalf("oracle error %v, lister accepted %q", werr, got)
	case werr == nil && gerr != nil:
		t.Fatalf("oracle accepted %q, lister error %v", want, gerr)
	case werr == nil && !reflect.DeepEqual(got, want):
		t.Fatalf("names differ:\n lister %q\n oracle %q", got, want)
	case werr != nil:
		for _, sentinel := range []error{errArchiveLink, errArchiveTooBig} {
			if (werr == sentinel) != (gerr == sentinel) {
				t.Fatalf("oracle error %v, lister error %v", werr, gerr)
			}
		}
	}
}

type zipMember struct {
	name    string
	creator uint16 // high byte of CreatorVersion
	mode    fs.FileMode
	attrs   uint32 // raw external attributes, when mode is 0
}

func writerZip(t testing.TB, comment string, members ...zipMember) []byte {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, m := range members {
		h := &zip.FileHeader{Name: m.name, Method: zip.Store}
		if m.mode != 0 {
			h.SetMode(m.mode)
		} else {
			h.CreatorVersion = m.creator << 8
			h.ExternalAttrs = m.attrs
		}
		w, err := zw.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		if h.Mode().IsDir() {
			continue
		}
		if _, err := w.Write([]byte("data")); err != nil {
			t.Fatal(err)
		}
	}
	if comment != "" {
		if err := zw.SetComment(comment); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// eocdAt returns the offset of the end of central directory record.
func eocdAt(b []byte) int {
	return bytes.LastIndex(b, []byte("PK\x05\x06"))
}

// firstCentral returns the offset of the first central directory header.
func firstCentral(b []byte) int {
	return bytes.Index(b, []byte("PK\x01\x02"))
}

func patched(b []byte, f func(b []byte)) []byte {
	c := append([]byte(nil), b...)
	f(c)
	return c
}

// toZip64 rewrites a zip's end record as a zip64 end record, locator and a
// saturated end record.
func toZip64(b []byte, records uint64) []byte {
	e := eocdAt(b)
	dirSize := binary.LittleEndian.Uint32(b[e+12:])
	dirOff := binary.LittleEndian.Uint32(b[e+16:])
	out := append([]byte(nil), b[:e]...)
	z64 := len(out)
	rec := make([]byte, 56)
	binary.LittleEndian.PutUint32(rec[0:], 0x06064b50)
	binary.LittleEndian.PutUint64(rec[4:], 44)
	binary.LittleEndian.PutUint64(rec[24:], records)
	binary.LittleEndian.PutUint64(rec[32:], records)
	binary.LittleEndian.PutUint64(rec[40:], uint64(dirSize))
	binary.LittleEndian.PutUint64(rec[48:], uint64(dirOff))
	out = append(out, rec...)
	loc := make([]byte, 20)
	binary.LittleEndian.PutUint32(loc[0:], 0x07064b50)
	binary.LittleEndian.PutUint64(loc[8:], uint64(z64))
	binary.LittleEndian.PutUint32(loc[16:], 1)
	out = append(out, loc...)
	end := make([]byte, 22)
	binary.LittleEndian.PutUint32(end[0:], 0x06054b50)
	binary.LittleEndian.PutUint16(end[8:], 0xffff)
	binary.LittleEndian.PutUint16(end[10:], 0xffff)
	binary.LittleEndian.PutUint32(end[12:], 0xffffffff)
	binary.LittleEndian.PutUint32(end[16:], 0xffffffff)
	return append(out, end...)
}

type zipCase struct {
	name string
	data []byte
}

func zipCorpus(t testing.TB) []zipCase {
	plain := writerZip(t, "", zipMember{name: "a.txt", mode: 0o644}, zipMember{name: "dir/", mode: fs.ModeDir | 0o755},
		zipMember{name: "dir/b", mode: 0o755})
	rnd := make([]byte, 2048)
	rand.New(rand.NewSource(4279)).Read(rnd)
	e := eocdAt(plain)
	c := firstCentral(plain)

	// A raw member whose sizes need the zip64 extra field.
	zip64Extra := func() []byte {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		w, err := zw.CreateRaw(&zip.FileHeader{Name: "big", Method: zip.Store,
			CompressedSize64: 4, UncompressedSize64: 5 << 30})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte("data")); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}()
	// Offsets already adjusted for a prefix (as zip -A does), with a central
	// directory size one byte short: the computed base offset is 1, but a
	// header sits at the declared offset, so archive/zip uses 0.
	prefix := bytes.Repeat([]byte("#"), 64)
	adjusted := patched(append(append([]byte(nil), prefix...), plain...), func(b []byte) {
		e := eocdAt(b)
		off := binary.LittleEndian.Uint32(b[e+16:])
		binary.LittleEndian.PutUint32(b[e+16:], off+uint32(len(prefix)))
		size := binary.LittleEndian.Uint32(b[e+12:])
		binary.LittleEndian.PutUint32(b[e+12:], size-1)
	})

	return []zipCase{
		{"plain", plain},
		{"zip64 extra", zip64Extra},
		{"base offset reset", adjusted},
		{"absolute and dotdot names", writerZip(t, "", zipMember{name: "/usr/local/bin/gh", mode: 0o755},
			zipMember{name: "../../bin/gh", mode: 0o755})},
		{"comment", writerZip(t, "an archive comment", zipMember{name: "a", mode: 0o644})},
		{"prepended data", append(bytes.Repeat([]byte("#!/bin/sh\n"), 30), plain...)},
		{"unix symlink", writerZip(t, "", zipMember{name: "a", mode: 0o644}, zipMember{name: "s", mode: fs.ModeSymlink | 0o777})},
		{"macos symlink", writerZip(t, "", zipMember{name: "s", creator: 19, attrs: 0xa1ff << 16})},
		{"msdos symlink bits", writerZip(t, "", zipMember{name: "s", creator: 0, attrs: 0xa1ff << 16})},
		{"ntfs symlink bits", writerZip(t, "", zipMember{name: "s", creator: 11, attrs: 0xa1ff << 16})},
		{"other creator symlink bits", writerZip(t, "", zipMember{name: "s", creator: 7, attrs: 0xa1ff << 16})},
		{"backslash name", writerZip(t, "", zipMember{name: `..\..\bin\gh`, creator: 0})},
		{"zip64 end", toZip64(plain, 3)},
		{"zip64 end wrong count", toZip64(plain, 4)},
		{"zip64 bad locator offset", patched(toZip64(plain, 3), func(b []byte) {
			l := eocdAt(b) - 20
			binary.LittleEndian.PutUint64(b[l+8:], 1<<62)
		})},
		{"zip64 missing record", patched(toZip64(plain, 3), func(b []byte) {
			l := eocdAt(b) - 20
			binary.LittleEndian.PutUint64(b[l+8:], 0)
		})},
		{"zip64 extra missing", patched(plain, func(b []byte) {
			binary.LittleEndian.PutUint32(b[c+24:], 0xffffffff)
		})},
		{"record count mismatch", patched(plain, func(b []byte) {
			binary.LittleEndian.PutUint16(b[e+10:], 7)
		})},
		{"record count off by 65536", patched(plain, func(b []byte) {
			binary.LittleEndian.PutUint16(b[e+10:], 3)
			binary.LittleEndian.PutUint16(b[e+8:], 3)
		})},
		{"bad comment length", patched(plain, func(b []byte) {
			binary.LittleEndian.PutUint16(b[e+20:], 1)
		})[:len(plain)]},
		{"directory offset past end", patched(plain, func(b []byte) {
			binary.LittleEndian.PutUint32(b[e+16:], uint32(len(plain)))
		})},
		{"directory size too big", patched(plain, func(b []byte) {
			binary.LittleEndian.PutUint32(b[e+12:], 0x7fffffff)
		})},
		{"cut end record", plain[:len(plain)-5]},
		{"cut central directory", append(append([]byte(nil), plain[:c+20]...), plain[e:]...)},
		{"bad central signature", patched(plain, func(b []byte) { b[c+2] = 9 })},
		{"empty archive", writerZip(t, "")},
		{"empty", nil},
		{"random", rnd},
		{"tar", tarCat(fileEntry(ustar("f", '0', 1), "x"), tarEnd())},
	}
}

func TestZipListerMatchesArchiveZip(t *testing.T) {
	for _, c := range zipCorpus(t) {
		t.Run(c.name, func(t *testing.T) { checkZipRelation(t, c.data) })
	}
}

func TestZipListerVerdicts(t *testing.T) {
	want := map[string]error{
		"unix symlink":               errArchiveLink,
		"macos symlink":              errArchiveLink,
		"msdos symlink bits":         nil,
		"ntfs symlink bits":          nil,
		"other creator symlink bits": nil,
		"plain":                      nil,
		"prepended data":             nil,
		"zip64 end":                  nil,
		"zip64 extra":                nil,
		"base offset reset":          nil,
	}
	for _, c := range zipCorpus(t) {
		w, ok := want[c.name]
		if !ok {
			continue
		}
		if _, err := zipMembersAt(bytes.NewReader(c.data), int64(len(c.data))); err != w {
			t.Errorf("%s: err %v, want %v", c.name, err, w)
		}
	}
}

func TestZipListerMemberCap(t *testing.T) {
	members := make([]zipMember, archiveMaxMembers+1)
	for i := range members {
		members[i] = zipMember{name: fmt.Sprintf("m%d", i), mode: 0o644}
	}
	// A symlink past the cap: the cap, not the link, is reported, as before.
	members[archiveMaxMembers] = zipMember{name: "s", mode: fs.ModeSymlink | 0o777}
	b := writerZip(t, "", members...)
	if _, err := zipMembersAt(bytes.NewReader(b), int64(len(b))); err != errArchiveTooBig {
		t.Fatalf("lister: %v, want errArchiveTooBig", err)
	}
	if _, err := zipOracle(b); err != errArchiveTooBig {
		t.Fatalf("oracle: %v, want errArchiveTooBig", err)
	}
	checkZipRelation(t, b[:len(b)-1])
}

func FuzzZipMembers(f *testing.F) {
	for _, c := range zipCorpus(f) {
		f.Add(c.data)
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		checkZipRelation(t, b)
	})
}

func TestArchiveListersInsecurePath(t *testing.T) {
	t.Setenv("GODEBUG", "tarinsecurepath=0,zipinsecurepath=0")
	for _, c := range zipCorpus(t) {
		t.Run("zip/"+c.name, func(t *testing.T) { checkZipRelation(t, c.data) })
	}
	for _, c := range tarCorpus(t) {
		t.Run("tar/"+c.name, func(t *testing.T) {
			allowed := noTarDivergence
			if c.divergent {
				allowed = tarDivergent
			}
			checkTarRelation(t, c.data, allowed)
		})
	}
	// The setting must bite: these are accepted by default.
	for name, b := range map[string][]byte{
		"tar": writerTarNames(t, "/usr/local/bin/gh"),
		"zip": writerZip(t, "", zipMember{name: "../../bin/gh", mode: 0o755}),
	} {
		var err error
		if name == "tar" {
			_, err = tarMembersFrom(bytes.NewReader(b))
		} else {
			_, err = zipMembersAt(bytes.NewReader(b), int64(len(b)))
		}
		if err != errTarInsecurePath && err != errZipInsecurePath {
			t.Errorf("%s under insecurepath=0: err %v, want an insecure-path error", name, err)
		}
	}
}

func TestGodebugSetting(t *testing.T) {
	for env, want := range map[string]string{
		"":                                    "",
		"zipinsecurepath=0":                   "0",
		"zipinsecurepath=0,zipinsecurepath=1": "1",
		"zipinsecurepath=1,zipinsecurepath=0": "0",
		"x=1,zipinsecurepath=0#bisect,y=2":    "0",
		"notzipinsecurepath=0":                "",
		"zipinsecurepath":                     "",
		"zipinsecurepath=a=b":                 "a=b",
	} {
		t.Setenv("GODEBUG", env)
		if got := godebugSetting("zipinsecurepath"); got != want {
			t.Errorf("GODEBUG=%q: got %q, want %q", env, got, want)
		}
	}
}
