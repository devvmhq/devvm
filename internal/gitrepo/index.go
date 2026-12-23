package gitrepo

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
)

// ErrIndex is IndexEntries' error for data that isn't a git index it
// reads: versions 2, 3 and 4.
var ErrIndex = errors.New("not a git index devvm reads")

// IndexEntry is one entry of a git index: its mode and its path.
type IndexEntry struct {
	Mode uint32
	Path string
}

// Gitlink is a gitlink's mode, a submodule's entry.
const Gitlink = 0o160000

// IndexEntries are the entries of data, a git index file's contents
// (gitformat-index(5)), as devvm reads them itself, so git opens no
// index a VM can write: versions 2 and 3, each entry padded to 8 bytes,
// and 4, whose paths are prefix-compressed. hashSize is the repo's object
// names' size in bytes, 20 for SHA-1 and 32 for SHA-256. Only this
// file's entries are read: a split index's shared entries are its shared
// index's (SharedIndex), and its entries that replace them, which have no
// path, aren't listed. A version 4 index whose paths take more than
// pathMax bytes on average, which its prefixes let a small index make, is
// ErrIndex.
func IndexEntries(data []byte, hashSize int) ([]IndexEntry, error) {
	entries, _, err := readEntries(data, hashSize)
	return entries, err
}

// SharedIndex is the name of the shared index file, in the same git dir,
// that data, a split index, takes the rest of its entries from (its link
// extension), sharedindex.<object name>; "" for an index that isn't split.
func SharedIndex(data []byte, hashSize int) (string, error) {
	_, at, err := readEntries(data, hashSize)
	if err != nil {
		return "", err
	}
	// Each extension: a 4-byte signature and a 4-byte size, then its data,
	// up to the index's trailing hash.
	for end := len(data) - hashSize; at+8 <= end; {
		sig, size := string(data[at:at+4]), int(binary.BigEndian.Uint32(data[at+4:at+8]))
		at += 8
		if size < 0 || at+size > end {
			return "", ErrIndex
		}
		if sig == "link" {
			if size < hashSize {
				return "", ErrIndex
			}
			return "sharedindex." + hex.EncodeToString(data[at:at+hashSize]), nil
		}
		at += size
	}
	return "", nil
}

// readEntries reads data's entries (IndexEntries), and where the
// extensions after them start.
func readEntries(data []byte, hashSize int) ([]IndexEntry, int, error) {
	if len(data) < 12 || !bytes.Equal(data[:4], []byte("DIRC")) {
		return nil, 0, ErrIndex
	}
	version := binary.BigEndian.Uint32(data[4:8])
	count := binary.BigEndian.Uint32(data[8:12])
	if version < 2 || version > 4 || int64(count) > int64(len(data)) {
		return nil, 0, ErrIndex
	}
	out := make([]IndexEntry, 0, count)
	at, prev := 12, ""
	// The paths' bytes in all, which version 4's prefixes let a small
	// index make far more of than its own size.
	paths, pathsMax := 0, min(int64(count)*pathMax, IndexMax)
	// ctime, mtime, dev, ino, mode, uid, gid, size: 40 bytes, then the
	// object name, then 16 bits of flags.
	fixed := 40 + hashSize + 2
	for range count {
		start := at
		if at+fixed > len(data) {
			return nil, 0, ErrIndex
		}
		mode := binary.BigEndian.Uint32(data[at+24 : at+28])
		flags := binary.BigEndian.Uint16(data[at+40+hashSize : at+fixed])
		at += fixed
		if flags&0x4000 != 0 { // extended flags, version 3 and up
			if version < 3 || at+2 > len(data) {
				return nil, 0, ErrIndex
			}
			at += 2
		}
		var path string
		if version == 4 {
			strip, n := offsetVarint(data[at:])
			if n <= 0 || strip > uint64(len(prev)) {
				return nil, 0, ErrIndex
			}
			at += n
			end := bytes.IndexByte(data[at:], 0)
			if end < 0 || int64(paths)+int64(len(prev)-int(strip)+end) > pathsMax { //nolint:gosec // strip is at most len(prev), checked above
				return nil, 0, ErrIndex
			}
			path = prev[:len(prev)-int(strip)] + string(data[at:at+end]) //nolint:gosec // strip is at most len(prev), checked above
			paths += len(path)
			at += end + 1
		} else {
			end := bytes.IndexByte(data[at:], 0)
			if end < 0 {
				return nil, 0, ErrIndex
			}
			path = string(data[at : at+end])
			// The entry, its name and 1 to 8 NULs, is a multiple of 8.
			at = start + (at+end-start+8)&^7
			if at > len(data) {
				return nil, 0, ErrIndex
			}
		}
		// A split index's entry that replaces one of its shared index's
		// has no path: the shared index's entry names it.
		if path != "" {
			out = append(out, IndexEntry{Mode: mode, Path: path})
		}
		prev = path
	}
	return out, at, nil
}

// IndexMax is the most of an index file, or a split index's shared index,
// that devvm reads, far past what a repo of millions of files has, and the
// most bytes its paths take in all.
const IndexMax = 1 << 30

// pathMax is the most bytes a version 4 index's paths take on average,
// Linux's PATH_MAX, past which no file system holds them: an index whose
// prefixes make longer ones isn't one devvm reads (ErrIndex), so its paths
// take at most IndexMax however it's made, and a version 2 or 3 index's
// take at most its own size.
const pathMax = 4096

// offsetVarint reads git's own variable-length number (varint.c's, the
// one its packs' offsets use), each byte's high bit saying another
// follows, each continuation adding one before the shift, and how many
// bytes it took; 0 for none read.
func offsetVarint(b []byte) (uint64, int) {
	var v uint64
	for i, c := range b {
		if i > 0 {
			if v > (1<<57)-2 {
				return 0, 0
			}
			v = (v + 1) << 7
		}
		v |= uint64(c & 0x7f)
		if c&0x80 == 0 {
			return v, i + 1
		}
	}
	return 0, 0
}
