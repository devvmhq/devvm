package gitrepo

import (
	"compress/zlib"
	"crypto/sha1" //nolint:gosec // git's own object names, SHA-1 repos', not a security check of its own
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"strconv"

	"github.com/devvmhq/devvm/internal/platform"
	"github.com/devvmhq/devvm/internal/safefile"
)

// ErrObjectHash is WriteObject's error for data whose hash isn't its
// object's name.
var ErrObjectHash = errors.New("an object's data isn't what its name says")

// objectType reports whether typ is one of git's object types.
func objectType(typ string) bool {
	switch typ {
	case "blob", "tree", "commit", "tag":
		return true
	}
	return false
}

// newHash is the repo's object hash.
func (r *Repo) newHash() hash.Hash {
	if r.format == "sha256" {
		return sha256.New()
	}
	return sha1.New() //nolint:gosec // git's own object names
}

// WriteObject writes the object oid, of type typ and size bytes, read
// from data, into the repo as a loose object, as git writes one: hashed
// as it's read, its header ("TYPE SIZE\0") first, and only renamed into
// place, objects/XX/REST, once its hash is oid (ErrObjectHash), from a
// new temp file beside it, the folder on the way made through no link.
// One the repo has as a regular file already stays, data read past it.
func (r *Repo) WriteObject(oid, typ string, size int64, data io.Reader) error {
	if !oidPattern.MatchString(oid) || len(oid) != r.newHash().Size()*2 || !objectType(typ) || size < 0 {
		return fmt.Errorf("%s: %w", oid, ErrObjectHash)
	}
	dir, err := within(r.common, "objects/"+oid[:2], true)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	name := oid[2:]
	if fi, err := dir.Lstat(name); err == nil && fi.Mode().IsRegular() {
		_, err := io.CopyN(io.Discard, data, size)
		return err
	}
	tmp := tmpName("tmp_obj_")
	f, err := dir.Create(tmp, 0o444)
	if err != nil {
		return err
	}
	err = deflate(f, r.newHash(), oid, typ, size, data)
	if err == nil {
		err = platform.Fsync(f) // on disk before a ref names it, without macOS's slow full sync
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = dir.Rename(tmp, name)
	}
	if err != nil {
		_ = dir.Remove(tmp)
	}
	return err
}

// deflate writes the object's header and size bytes of data into w,
// compressed as git's loose objects are, hashing both with h, and fails
// unless the hash is oid.
func deflate(w io.Writer, h hash.Hash, oid, typ string, size int64, data io.Reader) error {
	z := zlib.NewWriter(w)
	out := io.MultiWriter(z, h)
	if _, err := io.WriteString(out, typ+" "+strconv.FormatInt(size, 10)+"\x00"); err != nil {
		return err
	}
	if _, err := io.CopyN(out, data, size); err != nil {
		return err
	}
	if err := z.Close(); err != nil {
		return err
	}
	if hex.EncodeToString(h.Sum(nil)) != oid {
		return fmt.Errorf("%s: %w", oid, ErrObjectHash)
	}
	return nil
}

// objectFiles lists the object files in a repo's objects folder, dir:
// each loose object's, by its folder and name, and each pack's files
// that git reads (.pack, .idx, and .promisor, a partial clone's mark),
// as pack/NAME. Only regular files count, and no link is followed.
func objectFiles(dir *safefile.Root) ([]string, error) {
	entries, err := dir.ReadDir()
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		n := e.Name()
		loose := len(n) == 2 && isHex(n)
		if !e.IsDir() || !loose && n != "pack" {
			continue
		}
		sub, err := dir.OpenDir(n)
		if err != nil {
			continue // swapped meanwhile
		}
		files, err := sub.ReadDir()
		_ = sub.Close()
		if err != nil {
			continue
		}
		for _, f := range files {
			if !f.Type().IsRegular() || !objectFile(n, f.Name()) {
				continue
			}
			if out = append(out, n+"/"+f.Name()); len(out) > refsMax {
				return nil, errTooManyObjects
			}
		}
	}
	return out, nil
}

// errTooManyObjects is objectFiles' error past refsMax files.
var errTooManyObjects = errors.New("too many object files")

// objectFile reports whether name, in the objects folder's folder dir,
// is one git reads as objects.
func objectFile(dir, name string) bool {
	if dir != "pack" {
		return (len(name) == 38 || len(name) == 62) && isHex(name)
	}
	for _, ext := range []string{".pack", ".idx", ".promisor"} {
		if len(name) > len(ext)+5 && name[:5] == "pack-" && name[len(name)-len(ext):] == ext {
			return true
		}
	}
	return false
}

// isHex reports whether s is lower-case hex, as object names are.
func isHex(s string) bool {
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return s != ""
}
