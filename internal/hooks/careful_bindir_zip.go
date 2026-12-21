package hooks

import (
	"bufio"
	"encoding/binary"
	"errors"
	"io"
	"path/filepath"
	"strings"
)

// A package-local zip member lister for the `unzip -:` archive check (#4279).
// It ports archive/zip's Reader.init from Go 1.27.5 (find the end of central
// directory record, follow a zip64 locator, correct the base offset, then walk
// the central directory) and keeps only each member's name and whether
// FileHeader.Mode would report a symlink. It makes the same ReadAt and Read
// calls in the same order, so it succeeds and fails where the standard
// library does; the differential tests and FuzzZipMembers hold it to that,
// with archive/zip as the oracle. Like archive/zip it rejects non-local
// names only under GODEBUG zipinsecurepath=0.

var (
	errZipFormat         = errors.New("not a valid zip file")
	errZipCommentLength  = errors.New("invalid zip comment length")
	errZipNegativeOffset = errors.New("invalid zip directory offset")
	errZipInsecurePath   = errors.New("insecure zip file path")
)

const (
	zipDirectoryHeaderSig = 0x02014b50
	zipDirectoryEndSig    = 0x06054b50
	zipDirectory64LocSig  = 0x07064b50
	zipDirectory64EndSig  = 0x06064b50
	zipDirectoryHeaderLen = 46
	zipDirectoryEndLen    = 22
	zipDirectory64LocLen  = 20
	zipDirectory64EndLen  = 56

	zipExtraZip64   = 0x0001 // zip64 extended information extra field
	zipCreatorUnix  = 3
	zipCreatorMacOS = 19
	zipModeTypeMask = 0xf000 // S_IFMT
	zipModeSymlink  = 0xa000 // S_IFLNK
)

// zipEntry is one central directory record as the lister keeps it.
type zipEntry struct {
	name    string
	symlink bool
}

// listZip returns the first keep central directory entries of the zip held in
// r, and the total number of entries, which may exceed keep. Only the count is
// kept past keep, so a directory claiming millions of members costs no memory.
// With insecure set it rejects a non-local or backslashed name, as
// archive/zip does under GODEBUG zipinsecurepath=0.
func listZip(r io.ReaderAt, size int64, keep int, insecure bool) ([]zipEntry, int, error) {
	end, baseOffset, err := zipReadDirectoryEnd(r, size)
	if err != nil {
		return nil, 0, err
	}
	off := baseOffset + int64(end.directoryOffset)
	if off < 0 {
		return nil, 0, errZipNegativeOffset
	}
	buf := bufio.NewReader(io.NewSectionReader(r, off, size-off))

	// archive/zip reads headers until one is bad and reports that error only
	// when the count disagrees with the record count modulo 65536.
	var entries []zipEntry
	var scratch []byte
	count := 0
	sawInsecure := false
	for {
		e, err := zipReadDirectoryHeader(buf, &scratch, count < keep || insecure)
		if err == errZipFormat || err == io.ErrUnexpectedEOF {
			if uint16(count) != uint16(end.directoryRecords) {
				return nil, 0, err
			}
			if sawInsecure {
				return nil, 0, errZipInsecurePath
			}
			return entries, count, nil
		}
		if err != nil {
			return nil, 0, err
		}
		if insecure && e.name != "" && (!filepath.IsLocal(e.name) || strings.Contains(e.name, `\`)) {
			sawInsecure = true
		}
		if count < keep {
			entries = append(entries, e)
		}
		count++
	}
}

type zipDirectoryEnd struct {
	directoryRecords uint64
	directorySize    uint64
	directoryOffset  uint64
}

// zipReadBuf reads little-endian fields from the front of a byte slice.
type zipReadBuf []byte

func (b *zipReadBuf) uint16() uint16 {
	v := binary.LittleEndian.Uint16(*b)
	*b = (*b)[2:]
	return v
}

func (b *zipReadBuf) uint32() uint32 {
	v := binary.LittleEndian.Uint32(*b)
	*b = (*b)[4:]
	return v
}

func (b *zipReadBuf) uint64() uint64 {
	v := binary.LittleEndian.Uint64(*b)
	*b = (*b)[8:]
	return v
}

// zipReadDirectoryHeader reads one central directory header into scratch,
// which it grows as needed. Its errors match archive/zip's
// readDirectoryHeader: read errors as io.ReadFull reports them, errZipFormat
// for a bad signature or a missing zip64 field. The name is copied out only
// when wantName is set.
func zipReadDirectoryHeader(r io.Reader, scratch *[]byte, wantName bool) (zipEntry, error) {
	var hb [zipDirectoryHeaderLen]byte
	if _, err := io.ReadFull(r, hb[:]); err != nil {
		return zipEntry{}, err
	}
	b := zipReadBuf(hb[:])
	if b.uint32() != zipDirectoryHeaderSig {
		return zipEntry{}, errZipFormat
	}
	creatorVersion := b.uint16()
	b = b[14:] // reader version, flags, method, time, date, CRC-32
	compressedSize := b.uint32()
	uncompressedSize := b.uint32()
	filenameLen := int(b.uint16())
	extraLen := int(b.uint16())
	commentLen := int(b.uint16())
	b = b[4:] // start disk number and internal attributes
	externalAttrs := b.uint32()
	headerOffset := int64(b.uint32())
	n := filenameLen + extraLen + commentLen
	if cap(*scratch) < n {
		*scratch = make([]byte, n)
	}
	d := (*scratch)[:n]
	if _, err := io.ReadFull(r, d); err != nil {
		return zipEntry{}, err
	}

	// Only the zip64 extra can fail the header; the rest are ignored here.
	for extra := zipReadBuf(d[filenameLen : filenameLen+extraLen]); len(extra) >= 4; {
		fieldTag := extra.uint16()
		fieldSize := int(extra.uint16())
		if len(extra) < fieldSize {
			break
		}
		field := extra[:fieldSize]
		extra = extra[fieldSize:]
		if fieldTag != zipExtraZip64 {
			continue
		}
		if uncompressedSize == ^uint32(0) {
			if len(field) < 8 {
				return zipEntry{}, errZipFormat
			}
			field.uint64()
		}
		if compressedSize == ^uint32(0) {
			if len(field) < 8 {
				return zipEntry{}, errZipFormat
			}
			field.uint64()
		}
		if headerOffset == int64(^uint32(0)) {
			if len(field) < 8 {
				return zipEntry{}, errZipFormat
			}
			headerOffset = int64(field.uint64())
		}
	}

	var e zipEntry
	if wantName {
		e.name = string(d[:filenameLen])
	}
	// FileHeader.Mode: Unix and macOS creators carry a Unix mode in the high
	// 16 bits of the external attributes; MS-DOS modes are never symlinks.
	switch creatorVersion >> 8 {
	case zipCreatorUnix, zipCreatorMacOS:
		e.symlink = (externalAttrs>>16)&zipModeTypeMask == zipModeSymlink
	}
	return e, nil
}

// zipReadDirectoryEnd ports archive/zip's readDirectoryEnd.
func zipReadDirectoryEnd(r io.ReaderAt, size int64) (*zipDirectoryEnd, int64, error) {
	// Look for the end record in the last 1 KiB, then the last 65 KiB.
	var buf []byte
	var directoryEndOffset int64
	for i, bLen := range []int64{1024, 65 * 1024} {
		if bLen > size {
			bLen = size
		}
		buf = make([]byte, int(bLen))
		if _, err := r.ReadAt(buf, size-bLen); err != nil && err != io.EOF {
			return nil, 0, err
		}
		if p := zipFindSignatureInBlock(buf); p >= 0 {
			buf = buf[p:]
			directoryEndOffset = size - bLen + int64(p)
			break
		}
		if i == 1 || bLen == size {
			return nil, 0, errZipFormat
		}
	}

	b := zipReadBuf(buf[4:])
	b = b[4:] // disk numbers
	b.uint16()
	d := &zipDirectoryEnd{
		directoryRecords: uint64(b.uint16()),
		directorySize:    uint64(b.uint32()),
		directoryOffset:  uint64(b.uint32()),
	}
	if l := int(b.uint16()); l > len(b) {
		return nil, 0, errZipCommentLength
	}

	if d.directoryRecords == 0xffff || d.directorySize == 0xffffffff || d.directoryOffset == 0xffffffff {
		p, err := zipFindDirectory64End(r, directoryEndOffset)
		if err == nil && p >= 0 {
			directoryEndOffset = p
			err = zipReadDirectory64End(r, p, d)
		}
		if err != nil {
			return nil, 0, err
		}
	}

	maxInt64 := uint64(1<<63 - 1)
	if d.directorySize > maxInt64 || d.directoryOffset > maxInt64 {
		return nil, 0, errZipFormat
	}
	baseOffset := directoryEndOffset - int64(d.directorySize) - int64(d.directoryOffset)
	if o := baseOffset + int64(d.directoryOffset); o < 0 || o >= size {
		return nil, 0, errZipFormat
	}
	// A wrong non-zero base offset is ignored when a header sits at the
	// declared offset itself.
	if baseOffset > 0 {
		off := int64(d.directoryOffset)
		var scratch []byte
		if _, err := zipReadDirectoryHeader(io.NewSectionReader(r, off, size-off), &scratch, false); err == nil {
			baseOffset = 0
		}
	}
	return d, baseOffset, nil
}

func zipFindDirectory64End(r io.ReaderAt, directoryEndOffset int64) (int64, error) {
	locOffset := directoryEndOffset - zipDirectory64LocLen
	if locOffset < 0 {
		return -1, nil
	}
	buf := make([]byte, zipDirectory64LocLen)
	if _, err := r.ReadAt(buf, locOffset); err != nil {
		return -1, err
	}
	b := zipReadBuf(buf)
	if b.uint32() != zipDirectory64LocSig {
		return -1, nil
	}
	if b.uint32() != 0 {
		return -1, nil
	}
	p := b.uint64()
	if b.uint32() != 1 {
		return -1, nil
	}
	return int64(p), nil
}

func zipReadDirectory64End(r io.ReaderAt, offset int64, d *zipDirectoryEnd) error {
	buf := make([]byte, zipDirectory64EndLen)
	if _, err := r.ReadAt(buf, offset); err != nil {
		return err
	}
	b := zipReadBuf(buf)
	if b.uint32() != zipDirectory64EndSig {
		return errZipFormat
	}
	b = b[12+8+8:] // sizes, versions, disk numbers, records on this disk
	d.directoryRecords = b.uint64()
	d.directorySize = b.uint64()
	d.directoryOffset = b.uint64()
	return nil
}

func zipFindSignatureInBlock(b []byte) int {
	for i := len(b) - zipDirectoryEndLen; i >= 0; i-- {
		if binary.LittleEndian.Uint32(b[i:]) == zipDirectoryEndSig {
			n := int(b[i+zipDirectoryEndLen-2]) | int(b[i+zipDirectoryEndLen-1])<<8
			if n+zipDirectoryEndLen+i > len(b) {
				return -1
			}
			return i
		}
	}
	return -1
}
