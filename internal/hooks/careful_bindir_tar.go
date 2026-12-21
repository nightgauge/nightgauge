package hooks

import (
	"bytes"
	"errors"
	"io"
	"math"
	"path/filepath"
	"strconv"
	"strings"
)

// A package-local tar member lister for the `tar -P` archive check (#4279).
// It ports the header walk of archive/tar's Reader.Next from Go 1.27.5 and
// keeps only what the check needs: each member's name and whether it is a
// link. Linking archive/tar cost the release CLI more than 128 KiB stripped
// (#4193). The control flow follows the standard library's step for step, so
// the names, their order and the link verdict match it; the differential
// tests and FuzzTarMembers hold it to that, with archive/tar as the oracle.
// Where this code cannot follow the standard library it errors instead, so a
// divergence can only deny a command, never allow one. Like archive/tar it
// rejects non-local names only under GODEBUG tarinsecurepath=0.

const (
	tarBlockSize          = 512
	tarMaxSpecialFileSize = 1 << 20
	tarMaxSparseEntries   = 1 << 20
)

var (
	errTarHeader        = errors.New("invalid tar header")
	errTarFieldTooLong  = errors.New("tar header field too long")
	errTarSparseTooLong = errors.New("tar sparse map too long")
	// The standard library resolves a global PAX header whose records do not
	// parse in map order, so its name is not deterministic. Fail closed.
	errTarGlobalPAX    = errors.New("tar global PAX header with an invalid record")
	errTarInsecurePath = errors.New("insecure tar file path")
)

// Typeflags archive/tar distinguishes (its TypeReg ... TypeGNULongLink).
const (
	tarTypeRegA          = '\x00' // legacy regular file; a trailing "/" makes it a directory
	tarTypeReg           = '0'
	tarTypeLink          = '1' // hard link
	tarTypeSymlink       = '2'
	tarTypeChar          = '3'
	tarTypeBlock         = '4'
	tarTypeDir           = '5'
	tarTypeFifo          = '6'
	tarTypeXHeader       = 'x' // PAX records for the next header
	tarTypeXGlobalHeader = 'g' // PAX records for the archive, listed as a member
	tarTypeGNUSparse     = 'S'
	tarTypeGNULongName   = 'L'
	tarTypeGNULongLink   = 'K'
)

// Header block field offsets (archive/tar format.go).
const (
	tarOffName     = 0   // [100]
	tarOffMode     = 100 // [8]
	tarOffUID      = 108 // [8]
	tarOffGID      = 116 // [8]
	tarOffSize     = 124 // [12]
	tarOffMtime    = 136 // [12]
	tarOffChksum   = 148 // [8]
	tarOffTypeflag = 156
	tarOffMagic    = 257 // [6]
	tarOffVersion  = 263 // [2]
	tarOffDevMajor = 329 // [8]
	tarOffDevMinor = 337 // [8]
	tarOffPrefix   = 345 // USTAR [155], STAR [131]; GNU atime [12] and ctime [12]
	tarOffSTARTime = 476 // STAR atime [12] and ctime [12]
	tarOffSparse   = 386 // GNU: 4 sparse entries and the isextended byte
	tarOffRealSize = 483 // GNU [12]
	tarOffTrailer  = 508 // STAR [4]

	tarSparseEntrySize = 24 // offset [12], length [12]
)

type tarFormat int

const (
	tarFormatUnknown tarFormat = iota
	tarFormatV7
	tarFormatUSTAR // USTAR or PAX
	tarFormatGNU
	tarFormatSTAR
)

// tarLister walks the headers of a tar stream.
type tarLister struct {
	r        io.Reader
	insecure bool          // GODEBUG tarinsecurepath=0
	cur      tarFileReader // data section of the current header
	pad      int64
	blk      [tarBlockSize]byte
}

// tarFileReader is archive/tar's regFileReader: it reads at most nb bytes of
// one data section.
type tarFileReader struct {
	r  io.Reader
	nb int64
}

func (fr *tarFileReader) Read(b []byte) (n int, err error) {
	if int64(len(b)) > fr.nb {
		b = b[:fr.nb]
	}
	if len(b) > 0 {
		n, err = fr.r.Read(b)
		fr.nb -= int64(n)
	}
	switch {
	case err == io.EOF && fr.nb > 0:
		return n, io.ErrUnexpectedEOF
	case err == nil && fr.nb == 0:
		return n, io.EOF
	default:
		return n, err
	}
}

func newTarLister(r io.Reader) *tarLister {
	return &tarLister{r: r, cur: tarFileReader{r: r}}
}

// tarHeader is the part of a header the lister keeps.
type tarHeader struct {
	typeflag byte
	name     string
	size     int64
}

// next returns the next member's name and whether it is a hard or symbolic
// link, or io.EOF at the end of the archive. Like Reader.Next it first
// discards the rest of the previous member by reading it.
func (t *tarLister) next() (string, bool, error) {
	name, link, err := t.nextHeader()
	if err == nil && t.insecure && !filepath.IsLocal(name) {
		return name, link, errTarInsecurePath
	}
	return name, link, err
}

func (t *tarLister) nextHeader() (string, bool, error) {
	var paxHdrs map[string]string
	var gnuLongName string
	for {
		if err := tarDiscard(t.r, t.cur.nb); err != nil {
			return "", false, err
		}
		if _, err := tarTryReadFull(t.r, t.blk[:t.pad]); err != nil {
			return "", false, err
		}
		t.pad = 0

		hdr, err := t.readHeader()
		if err != nil {
			return "", false, err
		}
		if err := t.handleRegularFile(hdr); err != nil {
			return "", false, err
		}

		switch hdr.typeflag {
		case tarTypeXHeader, tarTypeXGlobalHeader:
			paxHdrs, err = t.parsePAX()
			if err != nil {
				return "", false, err
			}
			if hdr.typeflag == tarTypeXGlobalHeader {
				if err := tarMergePAX(&hdr, paxHdrs); err != nil {
					return "", false, errTarGlobalPAX
				}
				return hdr.name, false, nil
			}
			continue
		case tarTypeGNULongName, tarTypeGNULongLink:
			realname, err := t.readSpecialFile()
			if err != nil {
				return "", false, err
			}
			if hdr.typeflag == tarTypeGNULongName {
				gnuLongName = tarParseString(realname)
			}
			continue
		default:
			if err := tarMergePAX(&hdr, paxHdrs); err != nil {
				return "", false, err
			}
			if gnuLongName != "" {
				hdr.name = gnuLongName
			}
			if hdr.typeflag == tarTypeRegA {
				if strings.HasSuffix(hdr.name, "/") {
					hdr.typeflag = tarTypeDir
				} else {
					hdr.typeflag = tarTypeReg
				}
			}
			if err := t.handleRegularFile(hdr); err != nil {
				return "", false, err
			}
			if err := t.handleSparseFile(&hdr, paxHdrs); err != nil {
				return "", false, err
			}
			return hdr.name, hdr.typeflag == tarTypeLink || hdr.typeflag == tarTypeSymlink, nil
		}
	}
}

func tarHeaderOnlyType(flag byte) bool {
	switch flag {
	case tarTypeLink, tarTypeSymlink, tarTypeChar, tarTypeBlock, tarTypeDir, tarTypeFifo:
		return true
	}
	return false
}

func (t *tarLister) handleRegularFile(hdr tarHeader) error {
	nb := hdr.size
	if tarHeaderOnlyType(hdr.typeflag) {
		nb = 0
	}
	if nb < 0 {
		return errTarHeader
	}
	t.pad = -nb & (tarBlockSize - 1)
	t.cur = tarFileReader{r: t.r, nb: nb}
	return nil
}

// readHeader reads one header block. It returns io.EOF only after zero bytes,
// or exactly one zero block, then end of input, or after two zero blocks.
func (t *tarLister) readHeader() (tarHeader, error) {
	b := t.blk[:]
	if _, err := io.ReadFull(t.r, b); err != nil {
		return tarHeader{}, err
	}
	if tarZeroBlock(b) {
		if _, err := io.ReadFull(t.r, b); err != nil {
			return tarHeader{}, err
		}
		if tarZeroBlock(b) {
			return tarHeader{}, io.EOF
		}
		return tarHeader{}, errTarHeader
	}
	format := tarGetFormat(b)
	if format == tarFormatUnknown {
		return tarHeader{}, errTarHeader
	}

	var p tarParser
	hdr := tarHeader{typeflag: b[tarOffTypeflag], name: tarParseString(b[tarOffName:][:100])}
	hdr.size = p.parseNumeric(b[tarOffSize:][:12])
	p.parseNumeric(b[tarOffMode:][:8])
	p.parseNumeric(b[tarOffUID:][:8])
	p.parseNumeric(b[tarOffGID:][:8])
	p.parseNumeric(b[tarOffMtime:][:12])

	if format > tarFormatV7 {
		p.parseNumeric(b[tarOffDevMajor:][:8])
		p.parseNumeric(b[tarOffDevMinor:][:8])
		var prefix string
		switch format {
		case tarFormatUSTAR:
			prefix = tarParseString(b[tarOffPrefix:][:155])
		case tarFormatSTAR:
			prefix = tarParseString(b[tarOffPrefix:][:131])
			p.parseNumeric(b[tarOffSTARTime:][:12])
			p.parseNumeric(b[tarOffSTARTime+12:][:12])
		case tarFormatGNU:
			// Pre-Go 1.8 writers put a USTAR prefix where GNU keeps atime
			// and ctime; archive/tar falls back to it when those do not parse.
			var p2 tarParser
			if b[tarOffPrefix] != 0 {
				p2.parseNumeric(b[tarOffPrefix:][:12])
			}
			if b[tarOffPrefix+12] != 0 {
				p2.parseNumeric(b[tarOffPrefix+12:][:12])
			}
			if p2.err != nil {
				if s := tarParseString(b[tarOffPrefix:][:155]); tarIsASCII(s) {
					prefix = s
				}
			}
		}
		if len(prefix) > 0 {
			hdr.name = prefix + "/" + hdr.name
		}
	}
	return hdr, p.err
}

func tarZeroBlock(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

func tarIsASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 || s[i] == 0 {
			return false
		}
	}
	return true
}

// tarGetFormat verifies the checksum and guesses the format from the magic.
func tarGetFormat(b []byte) tarFormat {
	var p tarParser
	value := p.parseOctal(b[tarOffChksum:][:8])
	var unsigned, signed int64
	for i, c := range b {
		if tarOffChksum <= i && i < tarOffChksum+8 {
			c = ' '
		}
		unsigned += int64(c)
		signed += int64(int8(c))
	}
	if p.err != nil || (value != unsigned && value != signed) {
		return tarFormatUnknown
	}
	magic := string(b[tarOffMagic:][:6])
	version := string(b[tarOffVersion:][:2])
	trailer := string(b[tarOffTrailer:][:4])
	switch {
	case magic == "ustar\x00" && trailer == "tar\x00":
		return tarFormatSTAR
	case magic == "ustar\x00":
		return tarFormatUSTAR
	case magic == "ustar " && version == " \x00":
		return tarFormatGNU
	default:
		return tarFormatV7
	}
}

// tarParser records the last numeric field that failed to parse.
type tarParser struct{ err error }

func tarParseString(b []byte) string {
	if i := bytes.IndexByte(b, 0); i >= 0 {
		return string(b[:i])
	}
	return string(b)
}

// parseNumeric parses octal or GNU base-256 (binary) numbers.
func (p *tarParser) parseNumeric(b []byte) int64 {
	if len(b) > 0 && b[0]&0x80 != 0 {
		var inv byte
		if b[0]&0x40 != 0 {
			inv = 0xff
		}
		var x uint64
		for i, c := range b {
			c ^= inv
			if i == 0 {
				c &= 0x7f
			}
			if (x >> 56) > 0 {
				p.err = errTarHeader
				return 0
			}
			x = x<<8 | uint64(c)
		}
		if (x >> 63) > 0 {
			p.err = errTarHeader
			return 0
		}
		if inv == 0xff {
			return ^int64(x)
		}
		return int64(x)
	}
	return p.parseOctal(b)
}

func (p *tarParser) parseOctal(b []byte) int64 {
	b = bytes.Trim(b, " \x00")
	if len(b) == 0 {
		return 0
	}
	x, err := strconv.ParseUint(tarParseString(b), 8, 64)
	if err != nil || x > math.MaxInt64 {
		// A field past int64 would wrap negative; refuse it as a bad header.
		p.err = errTarHeader
		return 0
	}
	return int64(x)
}

// readSpecialFile reads a PAX or GNU long-name body, refusing one over 1 MiB.
func (t *tarLister) readSpecialFile() ([]byte, error) {
	buf, err := io.ReadAll(io.LimitReader(&t.cur, tarMaxSpecialFileSize+1))
	if len(buf) > tarMaxSpecialFileSize {
		return nil, errTarFieldTooLong
	}
	return buf, err
}

// parsePAX parses the records of a PAX header body. GNU sparse 0.0 offset and
// numbytes records are folded into one GNU.sparse.map record, as archive/tar
// does.
func (t *tarLister) parsePAX() (map[string]string, error) {
	buf, err := t.readSpecialFile()
	if err != nil {
		return nil, err
	}
	sbuf := string(buf)
	var sparseMap []string
	paxHdrs := make(map[string]string)
	for len(sbuf) > 0 {
		key, value, residual, err := tarParsePAXRecord(sbuf)
		if err != nil {
			return nil, errTarHeader
		}
		sbuf = residual
		switch key {
		case "GNU.sparse.offset", "GNU.sparse.numbytes":
			if (len(sparseMap)%2 == 0 && key != "GNU.sparse.offset") ||
				(len(sparseMap)%2 == 1 && key != "GNU.sparse.numbytes") ||
				strings.Contains(value, ",") {
				return nil, errTarHeader
			}
			sparseMap = append(sparseMap, value)
		default:
			paxHdrs[key] = value
		}
	}
	if len(sparseMap) > 0 {
		paxHdrs["GNU.sparse.map"] = strings.Join(sparseMap, ",")
	}
	return paxHdrs, nil
}

// tarParsePAXRecord parses one "%d %s=%s\n" record.
func tarParsePAXRecord(s string) (k, v, r string, err error) {
	nStr, rest, ok := strings.Cut(s, " ")
	if !ok {
		return "", "", s, errTarHeader
	}
	n, perr := strconv.ParseInt(nStr, 10, 0)
	if perr != nil || n < 5 || n > int64(len(s)) {
		return "", "", s, errTarHeader
	}
	n -= int64(len(nStr) + 1)
	if n <= 0 {
		return "", "", s, errTarHeader
	}
	rec, nl, rem := rest[:n-1], rest[n-1:n], rest[n:]
	if nl != "\n" {
		return "", "", s, errTarHeader
	}
	k, v, ok = strings.Cut(rec, "=")
	if !ok || k == "" || strings.Contains(k, "=") {
		return "", "", s, errTarHeader
	}
	switch k {
	case "path", "linkpath", "uname", "gname":
		ok = !strings.Contains(v, "\x00")
	default:
		ok = !strings.Contains(k, "\x00")
	}
	if !ok {
		return "", "", s, errTarHeader
	}
	return k, v, rem, nil
}

// tarMergePAX applies the PAX records archive/tar's mergePAX reads, with the
// same parse checks. Only path and size change what the lister reports.
func tarMergePAX(hdr *tarHeader, paxHdrs map[string]string) error {
	for k, v := range paxHdrs {
		if v == "" {
			continue
		}
		var err error
		switch k {
		case "path":
			hdr.name = v
		case "uid", "gid":
			_, err = strconv.ParseInt(v, 10, 64)
		case "atime", "mtime", "ctime":
			err = tarCheckPAXTime(v)
		case "size":
			hdr.size, err = strconv.ParseInt(v, 10, 64)
		}
		if err != nil {
			return errTarHeader
		}
	}
	return nil
}

// tarCheckPAXTime applies archive/tar's parsePAXTime checks.
func tarCheckPAXTime(s string) error {
	ss, sn, _ := strings.Cut(s, ".")
	if _, err := strconv.ParseInt(ss, 10, 64); err != nil {
		return errTarHeader
	}
	for i := 0; i < len(sn); i++ {
		if c := sn[i]; c < '0' || c > '9' {
			return errTarHeader
		}
	}
	return nil
}

// tarSparseCheck applies archive/tar's validateSparseEntries one entry at a
// time, so the map is never held in memory.
type tarSparseCheck struct {
	size    int64
	preEnd  int64
	count   int
	invalid bool
}

func (c *tarSparseCheck) add(offset, length int64) error {
	if c.count >= tarMaxSparseEntries {
		return errTarSparseTooLong
	}
	c.count++
	switch {
	case offset < 0 || length < 0:
		c.invalid = true
	case offset > math.MaxInt64-length:
		c.invalid = true
	case offset+length > c.size:
		c.invalid = true
	case c.preEnd > offset:
		c.invalid = true
	}
	// archive/tar stops comparing after the first bad entry by returning;
	// later entries cannot make it valid again, so only the flag matters.
	c.preEnd = offset + length
	return nil
}

func (t *tarLister) handleSparseFile(hdr *tarHeader, paxHdrs map[string]string) error {
	var check *tarSparseCheck
	var err error
	if hdr.typeflag == tarTypeGNUSparse {
		check, err = t.readOldGNUSparseMap(hdr)
	} else {
		check, err = t.readGNUSparsePAXHeaders(hdr, paxHdrs)
	}
	if err == nil && check != nil {
		if tarHeaderOnlyType(hdr.typeflag) || hdr.size < 0 || check.invalid {
			return errTarHeader
		}
	}
	return err
}

func (t *tarLister) readGNUSparsePAXHeaders(hdr *tarHeader, paxHdrs map[string]string) (*tarSparseCheck, error) {
	var is1x0 bool
	major, minor := paxHdrs["GNU.sparse.major"], paxHdrs["GNU.sparse.minor"]
	switch {
	case major == "0" && (minor == "0" || minor == "1"):
		is1x0 = false
	case major == "1" && minor == "0":
		is1x0 = true
	case major != "" || minor != "":
		return nil, nil
	case paxHdrs["GNU.sparse.map"] != "":
		is1x0 = false
	default:
		return nil, nil
	}
	if name := paxHdrs["GNU.sparse.name"]; name != "" {
		hdr.name = name
	}
	size := paxHdrs["GNU.sparse.size"]
	if size == "" {
		size = paxHdrs["GNU.sparse.realsize"]
	}
	if size != "" {
		n, err := strconv.ParseInt(size, 10, 64)
		if err != nil {
			return nil, errTarHeader
		}
		hdr.size = n
	}
	check := &tarSparseCheck{size: hdr.size}
	if is1x0 {
		return check, t.readGNUSparseMap1x0(check)
	}
	return check, tarReadGNUSparseMap0x1(paxHdrs, check)
}

// readOldGNUSparseMap reads the old GNU sparse map from the header and its
// extension blocks, which follow the header in the raw stream.
func (t *tarLister) readOldGNUSparseMap(hdr *tarHeader) (*tarSparseCheck, error) {
	b := t.blk[:]
	if tarGetFormat(b) != tarFormatGNU {
		return nil, errTarHeader
	}
	var p tarParser
	hdr.size = p.parseNumeric(b[tarOffRealSize:][:12])
	if p.err != nil {
		return nil, p.err
	}
	check := &tarSparseCheck{size: hdr.size}
	s := b[tarOffSparse:tarOffRealSize]
	totalSize := len(s)
	for totalSize < tarMaxSpecialFileSize {
		maxEntries := len(s) / tarSparseEntrySize
		for i := 0; i < maxEntries; i++ {
			e := s[i*tarSparseEntrySize:]
			if e[0] == 0x00 {
				break
			}
			offset := p.parseNumeric(e[0:12])
			length := p.parseNumeric(e[12:tarSparseEntrySize])
			if p.err != nil {
				return nil, p.err
			}
			if err := check.add(offset, length); err != nil {
				return nil, err
			}
		}
		if s[tarSparseEntrySize*maxEntries] > 0 { // isextended
			if _, err := tarMustReadFull(t.r, b); err != nil {
				return nil, err
			}
			s = b
			totalSize += len(s)
			continue
		}
		return check, nil
	}
	return nil, errTarSparseTooLong
}

// readGNUSparseMap1x0 reads the PAX 1.0 sparse map from the start of the data
// section: newline-terminated decimal fields, a count then offset/length
// pairs, read a block at a time and capped at 1 MiB.
func (t *tarLister) readGNUSparseMap1x0(check *tarSparseCheck) error {
	var (
		cntNewline int64
		buf        bytes.Buffer
		blk        [tarBlockSize]byte
		totalSize  int
	)
	feedTokens := func(n int64) error {
		for cntNewline < n {
			totalSize += len(blk)
			if totalSize > tarMaxSpecialFileSize {
				return errTarSparseTooLong
			}
			if _, err := tarMustReadFull(&t.cur, blk[:]); err != nil {
				return err
			}
			buf.Write(blk[:])
			for _, c := range blk {
				if c == '\n' {
					cntNewline++
				}
			}
		}
		return nil
	}
	nextToken := func() string {
		cntNewline--
		tok, _ := buf.ReadString('\n')
		return strings.TrimRight(tok, "\n")
	}
	if err := feedTokens(1); err != nil {
		return err
	}
	numEntries, err := strconv.ParseInt(nextToken(), 10, 0)
	if err != nil || numEntries < 0 || int(2*numEntries) < int(numEntries) {
		return errTarHeader
	}
	if err := feedTokens(2 * numEntries); err != nil {
		return err
	}
	for i := int64(0); i < numEntries; i++ {
		offset, err1 := strconv.ParseInt(nextToken(), 10, 64)
		length, err2 := strconv.ParseInt(nextToken(), 10, 64)
		if err1 != nil || err2 != nil {
			return errTarHeader
		}
		if err := check.add(offset, length); err != nil {
			return err
		}
	}
	return nil
}

// tarReadGNUSparseMap0x1 reads the PAX 0.0/0.1 sparse map from the records.
func tarReadGNUSparseMap0x1(paxHdrs map[string]string, check *tarSparseCheck) error {
	numEntries, err := strconv.ParseInt(paxHdrs["GNU.sparse.numblocks"], 10, 0)
	if err != nil || numEntries < 0 || int(2*numEntries) < int(numEntries) {
		return errTarHeader
	}
	sparseMap := strings.Split(paxHdrs["GNU.sparse.map"], ",")
	if len(sparseMap) == 1 && sparseMap[0] == "" {
		sparseMap = sparseMap[:0]
	}
	if int64(len(sparseMap)) != 2*numEntries {
		return errTarHeader
	}
	for len(sparseMap) >= 2 {
		offset, err1 := strconv.ParseInt(sparseMap[0], 10, 64)
		length, err2 := strconv.ParseInt(sparseMap[1], 10, 64)
		if err1 != nil || err2 != nil {
			return errTarHeader
		}
		if err := check.add(offset, length); err != nil {
			return err
		}
		sparseMap = sparseMap[2:]
	}
	return nil
}

// tarMustReadFull is io.ReadFull that reports io.EOF as io.ErrUnexpectedEOF.
func tarMustReadFull(r io.Reader, b []byte) (int, error) {
	n, err := tarTryReadFull(r, b)
	if err == io.EOF {
		err = io.ErrUnexpectedEOF
	}
	return n, err
}

// tarTryReadFull is io.ReadFull that reports io.EOF however few bytes it read.
func tarTryReadFull(r io.Reader, b []byte) (n int, err error) {
	for len(b) > n && err == nil {
		var nn int
		nn, err = r.Read(b[n:])
		n += nn
	}
	if len(b) == n && err == io.EOF {
		err = nil
	}
	return n, err
}

// tarDiscard skips n bytes by reading them, so a byte cap on r counts them.
func tarDiscard(r io.Reader, n int64) error {
	copied, err := io.CopyN(io.Discard, r, n)
	if err == io.EOF && copied < n {
		err = io.ErrUnexpectedEOF
	}
	return err
}
