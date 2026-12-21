package hooks

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/bzip2"
	"compress/gzip"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// Differential tests for the package-local tar lister (#4279). archive/tar is
// the oracle: tarOracle is the body tarMembers had before #4279. The relation
// held on every input: when the oracle errors the lister errors, and when the
// oracle succeeds the lister returns the same names in the same order, or
// errors. A lister-only error is allowed only for the constructs in
// tarDivergent, each named in docs/RELEASE_BINARIES.md.

// tarOracle is tarMembers as it was with archive/tar, over a byte slice.
func tarOracle(b []byte) ([]string, error) {
	br := bufio.NewReader(bytes.NewReader(b))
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
		return nil, errors.New("no tar members read")
	}
	return names, nil
}

// tarStep is one Next call: what it returned and how many bytes of the
// stream had been read when it returned.
type tarStep struct {
	name     string
	link     bool
	end, bad bool
	consumed int64
}

// tarTraceOracle and tarTraceLister walk a raw (uncompressed) stream and
// record every step, so the byte cap is compared step by step: the cap check
// runs after each Next, so equal consumption means equal cap verdicts.
func tarTraceOracle(b []byte) []tarStep {
	lr := &io.LimitedReader{R: bytes.NewReader(b), N: 1 << 40}
	tr := tar.NewReader(lr)
	var steps []tarStep
	for len(steps) <= archiveMaxMembers+1 {
		h, err := tr.Next()
		s := tarStep{consumed: 1<<40 - lr.N}
		switch {
		case err == io.EOF:
			s.end = true
		case err != nil:
			s.bad = true
		default:
			s.name, s.link = h.Name, h.Typeflag == tar.TypeSymlink || h.Typeflag == tar.TypeLink
		}
		steps = append(steps, s)
		if err != nil {
			break
		}
	}
	return steps
}

func tarTraceLister(b []byte) ([]tarStep, error) {
	lr := &io.LimitedReader{R: bytes.NewReader(b), N: 1 << 40}
	tl := newTarLister(lr)
	tl.insecure = godebugSetting("tarinsecurepath") == "0"
	var steps []tarStep
	var last error
	for len(steps) <= archiveMaxMembers+1 {
		name, link, err := tl.next()
		s := tarStep{consumed: 1<<40 - lr.N}
		switch {
		case err == io.EOF:
			s.end = true
		case err != nil:
			s.bad, last = true, err
		default:
			s.name, s.link = name, link
		}
		steps = append(steps, s)
		if err != nil {
			break
		}
	}
	return steps, last
}

// checkTarRelation fails t when the lister is less strict than the oracle,
// or diverges other than by a fail-closed error in allowed.
func checkTarRelation(t *testing.T, b []byte, allowed func(error) bool) {
	t.Helper()
	want, werr := tarOracle(b)
	got, gerr := tarMembersFrom(bytes.NewReader(b))
	switch {
	case werr != nil && gerr == nil:
		t.Fatalf("oracle error %v, lister accepted %q", werr, got)
	case werr == nil && gerr != nil:
		if !allowed(gerr) {
			t.Fatalf("oracle accepted %q, lister error %v", want, gerr)
		}
	case werr == nil && !reflect.DeepEqual(got, want):
		t.Fatalf("names differ:\n lister %q\n oracle %q", got, want)
	case werr != nil:
		for _, sentinel := range []error{errArchiveLink, errArchiveTooBig} {
			if (werr == sentinel) != (gerr == sentinel) {
				t.Fatalf("oracle error %v, lister error %v", werr, gerr)
			}
		}
	}

	// The raw-stream trace: steps match until the oracle fails or the
	// lister fails closed, and the lister never reads past the oracle.
	ws := tarTraceOracle(b)
	gs, lerr := tarTraceLister(b)
	for i := range ws {
		if i >= len(gs) {
			t.Fatalf("lister trace ended at step %d, oracle has %d", len(gs), len(ws))
		}
		w, g := ws[i], gs[i]
		if g.bad && !w.bad {
			if !allowed(lerr) {
				t.Fatalf("step %d: oracle %+v, lister error %v", i, w, lerr)
			}
			return
		}
		if w != g {
			if w.bad && g.bad && g.consumed == w.consumed {
				return
			}
			t.Fatalf("step %d: oracle %+v, lister %+v", i, w, g)
		}
	}
}

func noTarDivergence(error) bool { return false }

// tarDivergent names the lister-only errors: a global PAX header with a
// record archive/tar's mergePAX rejects, whose name archive/tar resolves in
// map order.
func tarDivergent(err error) bool { return err == errTarGlobalPAX }

// --- byte-level tar builders ---

type rawTarHdr struct {
	name, linkname, prefix string
	typ                    byte
	size                   int64
	sizeField              []byte // overrides size when set (base-256)
	magic, version         string
	trailer                string // STAR "tar\x00"
	patch                  func(b []byte)
	signed                 bool // write the signed checksum
	badSum                 bool
}

func (h rawTarHdr) block() []byte {
	b := make([]byte, tarBlockSize)
	copy(b[0:100], h.name)
	copy(b[100:108], "0000644\x00")
	copy(b[108:116], "0000000\x00")
	copy(b[116:124], "0000000\x00")
	if h.sizeField != nil {
		copy(b[124:136], h.sizeField)
	} else {
		copy(b[124:136], fmt.Sprintf("%011o\x00", h.size))
	}
	copy(b[136:148], "00000000000\x00")
	b[156] = h.typ
	copy(b[157:257], h.linkname)
	copy(b[257:263], h.magic)
	copy(b[263:265], h.version)
	copy(b[345:500], h.prefix)
	copy(b[508:512], h.trailer)
	if h.patch != nil {
		h.patch(b)
	}
	var unsigned, signed int64
	for i, c := range b {
		if 148 <= i && i < 156 {
			c = ' '
		}
		unsigned += int64(c)
		signed += int64(int8(c))
	}
	sum := unsigned
	if h.signed {
		sum = signed
	}
	if h.badSum {
		sum++
	}
	copy(b[148:156], fmt.Sprintf("%06o\x00 ", sum))
	return b
}

func ustar(name string, typ byte, size int64) rawTarHdr {
	return rawTarHdr{name: name, typ: typ, size: size, magic: "ustar\x00", version: "00"}
}

func gnuHdr(name string, typ byte, size int64) rawTarHdr {
	return rawTarHdr{name: name, typ: typ, size: size, magic: "ustar ", version: " \x00"}
}

func tarPad(data []byte) []byte {
	n := len(data) + int(-int64(len(data))&(tarBlockSize-1))
	out := make([]byte, n)
	copy(out, data)
	return out
}

func tarEnd() []byte { return make([]byte, 2*tarBlockSize) }

func tarCat(parts ...[]byte) []byte { return bytes.Join(parts, nil) }

func paxRec(k, v string) string {
	size := len(k) + len(v) + 3
	size += len(strconv.Itoa(size))
	rec := strconv.Itoa(size) + " " + k + "=" + v + "\n"
	if len(rec) != size {
		size = len(rec)
		rec = strconv.Itoa(size) + " " + k + "=" + v + "\n"
	}
	return rec
}

// paxEntry is a PAX header of type typ ('x' or 'g') with the given records.
func paxEntry(typ byte, recs ...string) []byte {
	body := []byte(strings.Join(recs, ""))
	return tarCat(ustar("PaxHeaders/x", typ, int64(len(body))).block(), tarPad(body))
}

func fileEntry(h rawTarHdr, data string) []byte {
	return tarCat(h.block(), tarPad([]byte(data)))
}

func writerTar(t testing.TB, format tar.Format, hdrs ...*tar.Header) []byte {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, h := range hdrs {
		if h.Format == tar.FormatUnknown {
			h.Format = format
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatalf("WriteHeader %q: %v", h.Name, err)
		}
		if h.Size > 0 {
			if _, err := tw.Write(bytes.Repeat([]byte("x"), int(h.Size))); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func gzipBytes(t testing.TB, b []byte) []byte {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// tarBzip2Fixture is a USTAR archive holding d/a.txt ("hi\n"), bzip2 -9.
const tarBzip2Fixture = "425a6839314159265359cbf0618100006f7b80c9900000c001fd80002064601e400808200054421184d3046c88da09289a3434d1ea069a07ddc87a104608422756bc696114087055e53a6b450708a2c41671b288dad501dc93ea69134908888806c5dc914e142432fc186040"

type tarCase struct {
	name string
	data []byte
	// divergent marks the fixtures where the lister fails closed and the
	// oracle does not.
	divergent bool
}

func tarCorpus(t testing.TB) []tarCase {
	reg := func(name string, size int64) *tar.Header {
		return &tar.Header{Name: name, Typeflag: tar.TypeReg, Size: size, Mode: 0o644}
	}
	plain := writerTar(t, tar.FormatUSTAR, reg("a.txt", 3), reg("dir/b.txt", 600))
	bz, err := hex.DecodeString(tarBzip2Fixture)
	if err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("d/", 60) + "file.txt" // 128 bytes
	longer := strings.Repeat("e", 300)
	zipData := func() []byte {
		b, _ := hex.DecodeString("504b0506000000000000000000000000000000000000")
		return b
	}()
	rnd := make([]byte, 4096)
	rand.New(rand.NewSource(4279)).Read(rnd)

	// Old GNU sparse: four map entries in the header, more in an extension block.
	gnuSparse := func(extended bool, entries [][2]int64, ext [][2]int64, realSize int64, data int64) []byte {
		h := gnuHdr("sparse.bin", 'S', data)
		h.patch = func(b []byte) {
			for i, e := range entries {
				copy(b[386+i*24:], fmt.Sprintf("%011o\x00%011o\x00", e[0], e[1]))
			}
			if extended {
				b[386+4*24] = 1
			}
			copy(b[483:495], fmt.Sprintf("%011o\x00", realSize))
		}
		out := h.block()
		if extended {
			eb := make([]byte, tarBlockSize)
			for i, e := range ext {
				copy(eb[i*24:], fmt.Sprintf("%011o\x00%011o\x00", e[0], e[1]))
			}
			out = tarCat(out, eb)
		}
		return tarCat(out, tarPad(bytes.Repeat([]byte("s"), int(data))))
	}

	base256 := make([]byte, 12)
	base256[0] = 0x80
	base256[11] = 5
	negSize := bytes.Repeat([]byte{0xff}, 12)

	cases := []tarCase{
		{name: "plain", data: plain},
		{name: "gzip", data: gzipBytes(t, plain)},
		{name: "bzip2", data: bz},
		{name: "ustar prefix", data: writerTar(t, tar.FormatUSTAR, reg(long, 1))},
		{name: "gnu long name", data: writerTar(t, tar.FormatGNU, reg(longer, 2))},
		{name: "gnu long link", data: writerTar(t, tar.FormatGNU,
			&tar.Header{Name: "l", Typeflag: tar.TypeSymlink, Linkname: longer})},
		{name: "pax path", data: writerTar(t, tar.FormatPAX, reg(longer, 1))},
		{name: "pax linkpath", data: writerTar(t, tar.FormatPAX,
			&tar.Header{Name: "l", Typeflag: tar.TypeSymlink, Linkname: longer})},
		{name: "absolute and dotdot names", data: writerTarNames(t, "/usr/local/bin/gh", "../../bin/gh")},
		{name: "symlink", data: writerTar(t, tar.FormatUSTAR, reg("a", 0),
			&tar.Header{Name: "s", Typeflag: tar.TypeSymlink, Linkname: "/usr/local/bin/gh"})},
		{name: "hardlink", data: writerTar(t, tar.FormatUSTAR, reg("a", 0),
			&tar.Header{Name: "h", Typeflag: tar.TypeLink, Linkname: "a"})},
		{name: "pax global", data: writerTar(t, tar.FormatPAX,
			&tar.Header{Name: "g", Typeflag: tar.TypeXGlobalHeader, PAXRecords: map[string]string{"path": "glob", "comment": "c"}},
			reg("a", 1))},
		{name: "pax global raw", data: tarCat(paxEntry('g', paxRec("path", "gp")), fileEntry(ustar("f", '0', 1), "x"), tarEnd())},
		{name: "pax global invalid uid", data: tarCat(paxEntry('g', paxRec("uid", "x")), fileEntry(ustar("f", '0', 1), "x"), tarEnd()), divergent: true},
		{name: "pax size", data: tarCat(paxEntry('x', paxRec("size", "700")), ustar("f", '0', 0).block(), tarPad(make([]byte, 700)), fileEntry(ustar("g", '0', 1), "y"), tarEnd())},
		{name: "pax bad size", data: tarCat(paxEntry('x', paxRec("size", "-")), fileEntry(ustar("f", '0', 1), "x"), tarEnd())},
		{name: "pax bad mtime", data: tarCat(paxEntry('x', paxRec("mtime", "1.x")), fileEntry(ustar("f", '0', 1), "x"), tarEnd())},
		{name: "pax good mtime", data: tarCat(paxEntry('x', paxRec("mtime", "-1.5"), paxRec("uid", "7")), fileEntry(ustar("f", '0', 1), "x"), tarEnd())},
		{name: "pax bad record", data: tarCat(ustar("PaxHeaders/x", 'x', 6).block(), tarPad([]byte("9 a=b\n")), fileEntry(ustar("f", '0', 1), "x"), tarEnd())},
		{name: "pax nul path", data: tarCat(paxEntry('x', paxRec("path", "a\x00b")), fileEntry(ustar("f", '0', 1), "x"), tarEnd())},
		{name: "pax path then long name", data: tarCat(paxEntry('x', paxRec("path", "pp")),
			gnuHdr("././@LongLink", 'L', 3).block(), tarPad([]byte("ln\x00")), fileEntry(gnuHdr("f", '0', 1), "x"), tarEnd())},
		{name: "special too long", data: tarCat(ustar("PaxHeaders/x", 'x', tarMaxSpecialFileSize+1).block(), make([]byte, tarMaxSpecialFileSize+512), tarEnd())},
		{name: "pax sparse 0.0", data: tarCat(paxEntry('x',
			paxRec("GNU.sparse.numblocks", "2"), paxRec("GNU.sparse.offset", "0"), paxRec("GNU.sparse.numbytes", "5"),
			paxRec("GNU.sparse.offset", "10"), paxRec("GNU.sparse.numbytes", "5"),
			paxRec("GNU.sparse.name", "real/name"), paxRec("GNU.sparse.size", "15")),
			fileEntry(ustar("GNUSparseFile.0/name", '0', 10), "0123456789"), tarEnd())},
		{name: "pax sparse 0.0 bad order", data: tarCat(paxEntry('x',
			paxRec("GNU.sparse.numbytes", "5")), fileEntry(ustar("f", '0', 1), "x"), tarEnd())},
		{name: "pax sparse 0.1", data: tarCat(paxEntry('x',
			paxRec("GNU.sparse.major", "0"), paxRec("GNU.sparse.minor", "1"), paxRec("GNU.sparse.numblocks", "1"),
			paxRec("GNU.sparse.map", "0,4"), paxRec("GNU.sparse.name", "zero/one"), paxRec("GNU.sparse.realsize", "8")),
			fileEntry(ustar("s", '0', 4), "abcd"), tarEnd())},
		{name: "pax sparse 0.1 overlap", data: tarCat(paxEntry('x',
			paxRec("GNU.sparse.numblocks", "2"), paxRec("GNU.sparse.map", "0,4,2,1"), paxRec("GNU.sparse.size", "8")),
			fileEntry(ustar("s", '0', 5), "abcde"), tarEnd())},
		{name: "pax sparse 0.1 count mismatch", data: tarCat(paxEntry('x',
			paxRec("GNU.sparse.numblocks", "3"), paxRec("GNU.sparse.map", "0,4")),
			fileEntry(ustar("s", '0', 4), "abcd"), tarEnd())},
		{name: "pax sparse 1.0", data: tarCat(paxEntry('x',
			paxRec("GNU.sparse.major", "1"), paxRec("GNU.sparse.minor", "0"),
			paxRec("GNU.sparse.name", "one/zero"), paxRec("GNU.sparse.realsize", "20")),
			ustar("s", '0', 512+4).block(), tarPad(append(tarPad([]byte("1\n0\n4\n")), "data"...)), fileEntry(ustar("next", '0', 0), ""), tarEnd())},
		{name: "pax sparse 1.0 beyond size", data: tarCat(paxEntry('x',
			paxRec("GNU.sparse.major", "1"), paxRec("GNU.sparse.minor", "0"), paxRec("GNU.sparse.realsize", "2")),
			ustar("s", '0', 512+4).block(), tarPad(append(tarPad([]byte("1\n0\n4\n")), "data"...)), tarEnd())},
		{name: "pax sparse 1.0 truncated map", data: tarCat(paxEntry('x',
			paxRec("GNU.sparse.major", "1"), paxRec("GNU.sparse.minor", "0"), paxRec("GNU.sparse.realsize", "20")),
			ustar("s", '0', 512).block(), tarPad([]byte("5\n0\n4\n")), tarEnd())},
		{name: "pax sparse unknown version", data: tarCat(paxEntry('x',
			paxRec("GNU.sparse.major", "2"), paxRec("GNU.sparse.name", "ignored")),
			fileEntry(ustar("s", '0', 1), "x"), tarEnd())},
		{name: "pax sparse on symlink", data: tarCat(paxEntry('x',
			paxRec("GNU.sparse.numblocks", "0"), paxRec("GNU.sparse.map", "")),
			ustar("s", '2', 0).block(), tarEnd())},
		{name: "gnu old sparse", data: tarCat(gnuSparse(false, [][2]int64{{0, 3}, {10, 3}}, nil, 20, 6), tarEnd())},
		{name: "gnu old sparse extended", data: tarCat(gnuSparse(true,
			[][2]int64{{0, 1}, {2, 1}, {4, 1}, {6, 1}}, [][2]int64{{8, 1}, {10, 1}}, 12, 6), tarEnd())},
		{name: "gnu old sparse invalid", data: tarCat(gnuSparse(false, [][2]int64{{0, 30}}, nil, 20, 6), tarEnd())},
		{name: "gnu old sparse on ustar", data: tarCat(fileEntry(ustar("s", 'S', 1), "x"), tarEnd())},
		{name: "base-256 size", data: tarCat(rawTarHdr{name: "b", typ: '0', sizeField: base256, magic: "ustar ", version: " \x00"}.block(), tarPad([]byte("12345")), tarEnd())},
		{name: "negative size", data: tarCat(rawTarHdr{name: "n", typ: '0', sizeField: negSize, magic: "ustar ", version: " \x00"}.block(), tarEnd())},
		{name: "negative size symlink", data: tarCat(rawTarHdr{name: "n", typ: '2', sizeField: negSize, magic: "ustar ", version: " \x00"}.block(), tarEnd())},
		{name: "signed checksum", data: tarCat(fileEntry(rawTarHdr{name: "\xe9t\xe9", typ: '0', size: 1, magic: "ustar\x00", version: "00", signed: true}, "x"), tarEnd())},
		{name: "bad checksum", data: tarCat(fileEntry(rawTarHdr{name: "f", typ: '0', size: 1, magic: "ustar\x00", version: "00", badSum: true}, "x"), tarEnd())},
		{name: "bad octal", data: tarCat(rawTarHdr{name: "f", typ: '0', size: 1, magic: "ustar\x00", version: "00",
			patch: func(b []byte) { copy(b[100:108], "09\x00") }}.block(), tarPad([]byte("x")), tarEnd())},
		{name: "v7", data: tarCat(fileEntry(rawTarHdr{name: "v7file", typ: 0, size: 2}, "ab"), tarEnd())},
		{name: "regA trailing slash", data: tarCat(rawTarHdr{name: "dir/", typ: 0, size: 512}.block(), fileEntry(ustar("after", '0', 1), "x"), tarEnd())},
		{name: "star prefix", data: tarCat(fileEntry(rawTarHdr{name: "f", typ: '0', size: 1, magic: "ustar\x00", version: "00",
			trailer: "tar\x00", prefix: "starprefix"}, "x"), tarEnd())},
		{name: "gnu pre-1.8 prefix", data: tarCat(fileEntry(rawTarHdr{name: "f", typ: '0', size: 1, magic: "ustar ", version: " \x00",
			prefix: "usr/local/bin"}, "x"), tarEnd())},
		{name: "gnu valid atime", data: tarCat(fileEntry(rawTarHdr{name: "f", typ: '0', size: 1, magic: "ustar ", version: " \x00",
			prefix: "00000000001\x00"}, "x"), tarEnd())},
		{name: "unknown typeflag", data: tarCat(fileEntry(ustar("f", 'Z', 3), "abc"), tarEnd())},
		{name: "truncated header", data: plain[:700]},
		{name: "truncated data", data: plain[:512+100]},
		{name: "truncated padding", data: plain[:512+3+10]},
		{name: "data after end", data: tarCat(fileEntry(ustar("f", '0', 1), "x"), tarEnd(), fileEntry(ustar("hidden", '0', 1), "y"))},
		{name: "one zero block then eof", data: tarCat(fileEntry(ustar("f", '0', 1), "x"), make([]byte, 512))},
		{name: "zero block then header", data: tarCat(fileEntry(ustar("f", '0', 1), "x"), make([]byte, 512), fileEntry(ustar("g", '0', 1), "y"))},
		{name: "no end marker", data: fileEntry(ustar("f", '0', 1), "x")},
		{name: "empty", data: nil},
		{name: "random", data: rnd},
		{name: "zip", data: zipData},
		{name: "gzip garbage", data: []byte{0x1f, 0x8b, 0, 0}},
	}
	return cases
}

func TestTarListerMatchesArchiveTar(t *testing.T) {
	for _, c := range tarCorpus(t) {
		t.Run(c.name, func(t *testing.T) {
			allowed := noTarDivergence
			if c.divergent {
				allowed = tarDivergent
				if _, err := tarOracle(c.data); err != nil {
					t.Fatalf("divergent fixture: oracle errors (%v); it is not a divergence", err)
				}
				if _, err := tarMembersFrom(bytes.NewReader(c.data)); !tarDivergent(err) {
					t.Fatalf("divergent fixture: lister error %v, want a named divergence", err)
				}
			}
			checkTarRelation(t, c.data, allowed)
		})
	}
}

func TestTarListerNames(t *testing.T) {
	cases := map[string][]string{
		"pax global":              {"glob", "a"},
		"pax sparse 0.0":          {"real/name"},
		"pax sparse 1.0":          {"one/zero", "next"},
		"star prefix":             {"starprefix/f"},
		"gnu pre-1.8 prefix":      {"usr/local/bin/f"},
		"gnu valid atime":         {"f"},
		"regA trailing slash":     {"dir/", "after"},
		"pax path then long name": {"ln"},
		"data after end":          {"f"},
	}
	for _, c := range tarCorpus(t) {
		want, ok := cases[c.name]
		if !ok {
			continue
		}
		got, err := tarMembersFrom(bytes.NewReader(c.data))
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %q, %v; want %q", c.name, got, err, want)
		}
	}
}

func TestTarListerMemberCap(t *testing.T) {
	var parts [][]byte
	for i := 0; i <= archiveMaxMembers; i++ {
		parts = append(parts, ustar(fmt.Sprintf("m%d", i), '0', 0).block())
	}
	parts = append(parts, tarEnd())
	b := tarCat(parts...)
	if _, err := tarMembersFrom(bytes.NewReader(b)); err != errArchiveTooBig {
		t.Fatalf("lister: %v, want errArchiveTooBig", err)
	}
	if _, err := tarOracle(b); err != errArchiveTooBig {
		t.Fatalf("oracle: %v, want errArchiveTooBig", err)
	}
}

// writerTarNames is a USTAR archive of empty regular files.
func writerTarNames(t testing.TB, names ...string) []byte {
	var hdrs []*tar.Header
	for _, n := range names {
		hdrs = append(hdrs, &tar.Header{Name: n, Typeflag: tar.TypeReg, Mode: 0o644})
	}
	return writerTar(t, tar.FormatUSTAR, hdrs...)
}

// TestTarListerByteCap drives the archiveMaxBytes cap end to end: one member
// declaring more data than the cap, gzipped, trips errArchiveTooBig in the
// lister and the oracle alike.
func TestTarListerByteCap(t *testing.T) {
	if testing.Short() {
		t.Skip("expands 256 MiB")
	}
	const size = archiveMaxBytes + 1<<20
	var buf bytes.Buffer
	zw, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := zw.Write(ustar("huge", '0', size).block()); err != nil {
		t.Fatal(err)
	}
	zero := make([]byte, 1<<20)
	for n := 0; n < size/len(zero); n++ {
		if _, err := zw.Write(zero); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := zw.Write(tarEnd()); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := tarMembersFrom(bytes.NewReader(buf.Bytes())); err != errArchiveTooBig {
		t.Fatalf("lister: %v, want errArchiveTooBig", err)
	}
	if _, err := tarOracle(buf.Bytes()); err != errArchiveTooBig {
		t.Fatalf("oracle: %v, want errArchiveTooBig", err)
	}
}

func FuzzTarMembers(f *testing.F) {
	for _, c := range tarCorpus(f) {
		if len(c.data) < 1<<16 {
			f.Add(c.data)
		}
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		checkTarRelation(t, b, tarDivergent)
	})
}

// An octal field past int64 is a bad header, never a wrapped negative value.
func TestTarParseOctalRefusesOverflow(t *testing.T) {
	var p tarParser
	if got := p.parseOctal([]byte("777777777777777777777")); got != math.MaxInt64 || p.err != nil {
		t.Fatalf("max int64: got %d, err %v", got, p.err)
	}
	p = tarParser{}
	if got := p.parseOctal([]byte("1000000000000000000000")); got != 0 || p.err != errTarHeader {
		t.Fatalf("2^63: got %d, err %v; want 0, errTarHeader", got, p.err)
	}
}
