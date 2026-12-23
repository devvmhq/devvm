package gitrepo

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/devvmhq/devvm/internal/safefile"
)

const (
	// refMax is the most of a loose ref's file devvm reads.
	refMax = 4096
	// packedMax is the most of a packed-refs file devvm reads.
	packedMax = 1 << 30
	// refsMax is the most entries devvm reads in a repo's refs folder,
	// files and folders, or of its packed-refs.
	refsMax = 1 << 21
)

// errTooManyRefs is Refs' error past refsMax.
var errTooManyRefs = errors.New("too many refs")

// oidPattern matches an object name, SHA-1's or SHA-256's.
var oidPattern = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

// Refs are a repo's refs, read by devvm (Repo.Refs): each direct ref's
// object, and each symbolic ref's target, by full name.
type Refs struct {
	Direct   map[string]string
	Symbolic map[string]string
}

// Refs reads the repo's refs as git does, a loose ref's file over the
// same name in packed-refs: every file beneath its common dir's refs
// folder, never through a link, and its packed-refs. A name git wouldn't
// take (RefName) is left out, as is a file that holds no ref.
func (r *Repo) Refs() (Refs, error) {
	out := Refs{Direct: map[string]string{}, Symbolic: map[string]string{}}
	packed, err := r.readFile(false, "packed-refs", packedMax)
	if err != nil {
		return Refs{}, err
	}
	if err := parsePacked(packed, out.Direct); err != nil {
		return Refs{}, err
	}
	dir, err := within(r.common, "refs", false)
	if errors.Is(err, fs.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return Refs{}, err
	}
	defer func() { _ = dir.Close() }()
	seen := 0
	return out, looseRefs(dir, "refs", &seen, out)
}

// parsePacked adds packed-refs' refs to direct: "OID NAME" lines, its
// header and peeled lines (^OID) left out.
func parsePacked(data []byte, direct map[string]string) error {
	s := bufio.NewScanner(bytes.NewReader(data))
	s.Buffer(nil, 1<<20)
	for n := 0; s.Scan(); n++ {
		if n >= refsMax {
			return errTooManyRefs
		}
		oid, name, ok := strings.Cut(s.Text(), " ")
		if ok && oidPattern.MatchString(oid) && RefName(name) {
			direct[name] = oid
		}
	}
	return s.Err()
}

// looseRefs adds the refs in dir, the folder at name, and in the folders
// beneath it, to out, counting entries in seen.
func looseRefs(dir *safefile.Root, name string, seen *int, out Refs) error {
	entries, err := dir.ReadDir()
	if err != nil {
		return err
	}
	for _, e := range entries {
		if *seen++; *seen > refsMax {
			return errTooManyRefs
		}
		full := name + "/" + e.Name()
		switch {
		case e.IsDir():
			sub, err := dir.OpenDir(e.Name())
			if err != nil {
				continue // swapped meanwhile: git would see no ref there either
			}
			err = looseRefs(sub, full, seen, out)
			_ = sub.Close()
			if err != nil {
				return err
			}
		case e.Type().IsRegular() && RefName(full):
			b, err := dir.Read(e.Name(), refMax, safefile.Opts{})
			if err != nil {
				continue
			}
			v := strings.TrimRight(string(b), "\n")
			if target, ok := strings.CutPrefix(v, "ref: "); ok && RefName(target) {
				out.Symbolic[full] = target
				delete(out.Direct, full)
			} else if oidPattern.MatchString(v) {
				out.Direct[full] = v
			}
		}
	}
	return nil
}

// Head is the repo's HEAD, its git dir's: the ref it names, or the object
// it's detached at.
func (r *Repo) Head() (symref, oid string, err error) {
	b, err := r.readFile(true, "HEAD", refMax)
	if err != nil {
		return "", "", err
	}
	v := strings.TrimRight(string(b), "\n")
	if target, ok := strings.CutPrefix(v, "ref: "); ok && RefName(target) {
		return target, "", nil
	}
	if oidPattern.MatchString(v) {
		return "", v, nil
	}
	return "", "", fmt.Errorf("%s: %w", filepath.Join(r.GitDir, "HEAD"), fs.ErrInvalid)
}

// RefName reports whether git takes name as a ref's full name, below
// refs/ (git check-ref-format): no part starts with a dot or ends with
// .lock, none is empty, and it has no .., @{, control character, space,
// ~ ^ : ? * [ or \, and doesn't end with a dot or a slash.
func RefName(name string) bool {
	if !strings.HasPrefix(name, "refs/") || strings.HasSuffix(name, ".") || strings.Contains(name, "..") ||
		strings.Contains(name, "@{") || name == "@" {
		return false
	}
	for _, c := range name {
		if c < 0x20 || c == 0x7f || strings.ContainsRune(" ~^:?*[\\", c) {
			return false
		}
	}
	for part := range strings.SplitSeq(name, "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}

// RefUpdate is a change to one ref: Name, a full name, from Old to New,
// each an object name, Old "" for a ref that mustn't be there, New "" to
// delete it. A symbolic ref is only deleted, its Old SymrefValue.
type RefUpdate struct{ Name, Old, New string }

// UpdateRefs makes ups in the repo, as git does: each ref's lock taken
// first (NAME.lock beside it, made only when nothing's there, the folders
// on the way made through no link), each ref checked to be its Old
// (ErrRefMoved), and only then each written, a new or moved one as its
// own file (loose), a deleted one taken out of packed-refs too (under
// packed-refs.lock) with its reflog. A new ref whose name another ref's
// file or folder takes is refused (ErrRefMoved), as git refuses it.
func (r *Repo) UpdateRefs(ups []RefUpdate) error {
	var locked []heldRef
	defer func() {
		for _, h := range locked {
			_ = h.dir.Remove(h.lock)
			_ = h.dir.Close()
		}
	}()
	for _, u := range ups {
		target, sym := strings.CutPrefix(u.Old, "ref: ")
		symOld := sym && RefName(target) && u.New == "" // a symbolic ref, deleted
		badOld := u.Old != "" && !oidPattern.MatchString(u.Old) && !symOld
		if !RefName(u.Name) || (u.New != "" && !oidPattern.MatchString(u.New)) || badOld {
			return fmt.Errorf("%s: %w", u.Name, fs.ErrInvalid)
		}
		h, err := r.lockRef(u)
		if err != nil {
			return err
		}
		locked = append(locked, h)
	}
	// Read under the locks: what each is now is what's compared.
	now, err := r.Refs()
	if err != nil {
		return err
	}
	for _, u := range ups {
		was := now.Direct[u.Name]
		if target, ok := now.Symbolic[u.Name]; ok {
			was = SymrefValue(target)
		}
		if was != u.Old || (u.New != "" && u.Old == "" && conflicts(now, u.Name)) {
			return fmt.Errorf("%s: %w", u.Name, ErrRefMoved)
		}
	}
	var gone []string
	for i, u := range ups {
		h := locked[i]
		if u.New == "" {
			gone = append(gone, u.Name)
			continue
		}
		if err := writeLock(h.dir, h.lock, []byte(u.New+"\n")); err != nil {
			return err
		}
		if err := h.dir.Rename(h.lock, h.base); err != nil {
			return err
		}
	}
	return r.deleteRefs(gone, locked, ups)
}

// heldRef is a ref's lock UpdateRefs holds: its folder, opened, its
// file's name in it and its lock's.
type heldRef struct {
	dir        *safefile.Root
	base, lock string
}

// lockRef takes u's ref's lock, making the folders on its way, as git
// does for a packed ref it deletes too.
func (r *Repo) lockRef(u RefUpdate) (heldRef, error) {
	dir, err := within(r.common, path.Dir(u.Name), true)
	if err != nil {
		return heldRef{}, fmt.Errorf("%s: %w", u.Name, errors.Join(ErrRefMoved, err))
	}
	base := path.Base(u.Name)
	f, err := dir.Create(base+".lock", 0o644)
	if err != nil {
		_ = dir.Close()
		return heldRef{}, fmt.Errorf("%s: %w", u.Name, errors.Join(ErrRefMoved, err))
	}
	_ = f.Close() // written once checked
	return heldRef{dir: dir, base: base, lock: base + ".lock"}, nil
}

// writeLock writes data into the lock file name in dir, which lockRef
// made, opened again through no link.
func writeLock(dir *safefile.Root, name string, data []byte) error {
	f, err := dir.Open(name, safefile.Opts{Write: true, OneLink: true})
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}

// conflicts reports whether a ref at name would clash with one of refs:
// one whose name is a folder on name's way, or one beneath name.
func conflicts(refs Refs, name string) bool {
	for _, set := range []map[string]string{refs.Direct, refs.Symbolic} {
		for other := range set {
			if strings.HasPrefix(name, other+"/") || strings.HasPrefix(other, name+"/") {
				return true
			}
		}
	}
	return false
}

// deleteRefs deletes the refs gone, whose locks locked holds (ups' order):
// out of packed-refs first, rewritten whole under its lock, then each
// loose file, then each reflog.
func (r *Repo) deleteRefs(gone []string, locked []heldRef, ups []RefUpdate) error {
	if len(gone) == 0 {
		return nil
	}
	if err := r.unpack(gone); err != nil {
		return err
	}
	for i, u := range ups {
		if u.New != "" {
			continue
		}
		h := locked[i]
		if fi, err := h.dir.Lstat(h.base); err == nil && fi.Mode().IsRegular() {
			if err := h.dir.Remove(h.base); err != nil {
				return err
			}
		}
		if logs, err := within(r.common, path.Dir("logs/"+u.Name), false); err == nil {
			if fi, err := logs.Lstat(h.base); err == nil && fi.Mode().IsRegular() {
				_ = logs.Remove(h.base) // as git does; a reflog left is only history
			}
			_ = logs.Close()
		}
	}
	return nil
}

// unpack takes the refs gone out of packed-refs, if it has any of them,
// under packed-refs.lock, each with its peeled line.
func (r *Repo) unpack(gone []string) error {
	// A look first, so a repo whose packed-refs has none of them is left
	// without a lock taken; then the rewrite reads it again under its lock.
	data, err := r.readFile(false, "packed-refs", packedMax)
	if _, dropped := without(data, gone); err != nil || !dropped {
		return err
	}
	return rewrite(r.common, "packed-refs", packedMax, func(old []byte) ([]byte, bool, error) {
		out, dropped := without(old, gone)
		return out, dropped, nil
	})
}

// without is packed-refs' data without the refs gone, each with its
// peeled line, and whether it had any of them.
func without(data []byte, gone []string) ([]byte, bool) {
	var out bytes.Buffer
	dropped, skipPeeled := false, false
	for line := range bytes.Lines(data) {
		text := strings.TrimRight(string(line), "\n")
		if strings.HasPrefix(text, "^") && skipPeeled {
			continue
		}
		skipPeeled = false
		if _, name, ok := strings.Cut(text, " "); ok && !strings.HasPrefix(text, "#") && slices.Contains(gone, name) {
			dropped, skipPeeled = true, true
			continue
		}
		out.Write(line)
	}
	return out.Bytes(), dropped
}
