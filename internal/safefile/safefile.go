// Package safefile reads files a VM can write, or swap: a project folder's, its .git's, a policy
// file, an agent's login. Each read opens its file without blocking, and without following a
// symbolic link at its end unless the caller asks (Follow), then checks the file it opened, not
// the name: a regular file (never a FIFO, a device or a folder: ErrNotRegular), with one hard link
// where asked (ErrLinked), at most its cap (ErrTooLong). So a FIFO swapped in after a check can't
// hold its reader, nor a link to /dev/zero flood it. A Root opens beneath a folder, never through
// a link out of it. Standard library only, so the proxy reads with it too.
package safefile

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

var (
	// ErrNotRegular is a read's error for a path that isn't a regular file (a FIFO, a device, a
	// folder), or, without Follow, a symbolic link.
	ErrNotRegular = errors.New("not a regular file")
	// ErrLinked is a read's error, with OneLink, for a file with more than one hard link.
	ErrLinked = errors.New("more than one hard link")
	// ErrTooLong is a read's error for a file past its cap.
	ErrTooLong = errors.New("too long")
)

// Opts says what a read accepts besides a regular file that isn't a symbolic link.
type Opts struct {
	// Follow follows a symbolic link at the path's end: beneath a Root, only to a file in it.
	Follow bool
	// OneLink refuses a file with another hard link, which a link in another folder could change.
	OneLink bool
	// Write opens it for writing too, as a log that's redacted and emptied in place is: what's
	// checked is the same.
	Write bool
}

// flags are the open flags for o.
func (o Opts) flags() int {
	f := os.O_RDONLY | noBlock
	if o.Write {
		f = os.O_RDWR | noBlock
	}
	if !o.Follow {
		f |= noFollow
	}
	return f
}

// File is a regular file Open opened, and what fstat said of it then.
type File struct {
	*os.File
	Info fs.FileInfo
}

// Open opens the regular file at path, as o says. Its caller closes it, and may read it as it
// likes: in full with ReadAll, or a part of it.
func Open(path string, o Opts) (*File, error) {
	f, err := os.OpenFile(path, o.flags(), 0) //nolint:gosec // the caller names the file; what it opened is checked
	return checked(path, f, err, o)
}

// Read reads the regular file at path, as o says, when it's at most limit bytes long.
func Read(path string, limit int64, o Opts) ([]byte, error) {
	f, err := Open(path, o)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return f.ReadAll(limit)
}

// Checked checks f, a file its caller opened another way, as Open checks its own: such as
// devvm paste's, opened through no link (platform.OpenNoLinks) with a call this package can't
// make on the standard library alone. Anything that isn't a regular file is ErrNotRegular, and
// with OneLink a file with another hard link is ErrLinked; Follow isn't Checked's, as the open
// was the caller's. A file it refuses is closed; one it takes is the caller's to close.
func Checked(f *os.File, o Opts) (*File, error) { return checked(f.Name(), f, nil, o) }

// checked is what an open of path gave, f or err, checked as o says: a link that isn't followed
// is ErrNotRegular, as is anything that isn't a regular file; with OneLink, a file with another
// hard link is ErrLinked. A file it refuses is closed.
func checked(path string, f *os.File, err error, o Opts) (*File, error) {
	if err != nil {
		if isLoop(err) {
			return nil, fmt.Errorf("%s: %w", path, ErrNotRegular)
		}
		return nil, err
	}
	fi, err := f.Stat()
	switch {
	case err != nil:
	case !fi.Mode().IsRegular():
		err = fmt.Errorf("%s: %w", path, ErrNotRegular)
	case o.OneLink && links(fi) > 1:
		err = fmt.Errorf("%s: %w", path, ErrLinked)
	default:
		return &File{File: f, Info: fi}, nil
	}
	_ = f.Close()
	return nil, err
}

// Name is the path f was opened at, clean: a Root's folder is opened as
// FOLDER/. (OpenRoot, OpenDir), which os.Root keeps in its files' names.
func (f *File) Name() string { return filepath.Clean(f.File.Name()) }

// ReadAll reads f to its end, when it's at most limit bytes long, as it was opened and as it's
// read (it may grow): ErrTooLong past it.
func (f *File) ReadAll(limit int64) ([]byte, error) {
	if f.Info.Size() > limit {
		return nil, fmt.Errorf("%s: %w", f.Name(), ErrTooLong)
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("%s: %w", f.Name(), ErrTooLong)
	}
	return b, nil
}

// Root is a folder whose files are opened beneath it (os.Root's): no name, and no symbolic link
// on the way, leads out of it.
type Root struct {
	root *os.Root
	// looked, when a test sets it, runs in Open between its look at name and its open, so the
	// test can swap the file there as a VM could.
	looked func()
}

// OpenRoot opens the folder dir as a Root, which its caller closes: as
// dir/., so a FIFO there fails at once rather than holding the open, as
// in OpenDir.
func OpenRoot(dir string) (*Root, error) {
	r, err := os.OpenRoot(filepath.Join(dir, ".") + string(filepath.Separator) + ".")
	if err != nil {
		return nil, err
	}
	return &Root{root: r}, nil
}

// Close closes the root's folder.
func (r *Root) Close() error { return r.root.Close() }

// Open opens the regular file at name in the root, as o says (Open's). os.Root follows a link at
// the end whatever the flags, so without Follow, name is looked at first (Lstat): a link there is
// refused, and the file opened must be the one that was there (ErrNotRegular when it changed).
func (r *Root) Open(name string, o Opts) (*File, error) {
	path := filepath.Join(r.root.Name(), name)
	var was fs.FileInfo
	if !o.Follow {
		fi, err := r.root.Lstat(name)
		if err != nil {
			return nil, err
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			return nil, fmt.Errorf("%s: %w", path, ErrNotRegular)
		}
		was = fi
		if r.looked != nil {
			r.looked()
		}
	}
	f, err := r.root.OpenFile(name, o.flags(), 0)
	file, err := checked(path, f, err, o)
	if err == nil && was != nil && !os.SameFile(was, file.Info) {
		_ = file.Close()
		return nil, fmt.Errorf("%s: %w", path, ErrNotRegular)
	}
	return file, err
}

// Read reads the regular file at name in the root, as o says, when it's at most limit bytes long.
func (r *Root) Read(name string, limit int64, o Opts) ([]byte, error) {
	f, err := r.Open(name, o)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return f.ReadAll(limit)
}

// Lstat is what's at name in the root, a link's own, never what it leads to.
func (r *Root) Lstat(name string) (fs.FileInfo, error) { return r.root.Lstat(name) }

// Remove deletes what's at name in the root: a link itself, never what it leads to.
func (r *Root) Remove(name string) error { return r.root.Remove(name) }

// Chmod sets the mode of the root's own folder, through the descriptor it was opened by
// (fchmodat on "."), never by its path again.
func (r *Root) Chmod(mode fs.FileMode) error { return r.root.Chmod(".", mode) }

// ChmodDir sets the mode of the folder at name in the root, by its name, as a folder of mode
// 000 can't be opened. It refuses anything else there (ErrSwapped), a link included, and one
// swapped in since it looked never leads it out of the root.
func (r *Root) ChmodDir(name string, mode fs.FileMode) error {
	if fi, err := r.root.Lstat(name); err != nil {
		return err
	} else if !fi.IsDir() {
		return &fs.PathError{Op: "chmod", Path: name, Err: ErrSwapped}
	}
	return r.root.Chmod(name, mode)
}

// MakeDir makes the folder name in the root with perm, when nothing is there, and opens it as
// OpenDir does: whatever was there already must be a folder, never a link (ErrSwapped). It
// tries mkdir only when nothing is there, as a sandbox that refuses making folders, such as
// the proxy's child's, can refuse it even where one is.
func (r *Root) MakeDir(name string, perm fs.FileMode) (*Root, error) {
	if _, err := r.root.Lstat(name); errors.Is(err, fs.ErrNotExist) {
		if err := r.root.Mkdir(name, perm); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
	}
	return r.OpenDir(name)
}

// Create makes a new file at name in the root, with perm, and opens it for writing: when anything
// at all is there, a link or a FIFO included, it fails (O_EXCL), and it never follows a link.
func (r *Root) Create(name string, perm fs.FileMode) (*os.File, error) {
	return r.root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL|noFollow, perm)
}

// Rename renames what's at oldname in the root to newname, both beneath it: whatever was at
// newname, a link included, is replaced, never followed.
func (r *Root) Rename(oldname, newname string) error { return r.root.Rename(oldname, newname) }

// Dir opens the root's own folder, through its descriptor, for a call that takes a folder's
// descriptor, such as linkat(2). Its caller closes it.
func (r *Root) Dir() (*os.File, error) {
	return r.root.OpenFile(".", os.O_RDONLY|noBlock, 0)
}

// Readlink is the target of the symbolic link at name in the root, as the link has it, which
// may lead out of it: read, never followed.
func (r *Root) Readlink(name string) (string, error) { return r.root.Readlink(name) }

// ErrSwapped is OpenDir's error for a folder that changed as it was opened, such as one swapped
// for a link.
var ErrSwapped = errors.New("changed as it was opened")

// OpenDir opens the folder at name in the root as a Root of its own, which its caller closes:
// what's at name once it's open must be a folder, never a link, and the folder opened (ErrSwapped), so a walk that opens each folder from its parent's Root, and each file by its
// own name in its folder's, never goes through a link, even one swapped in as it walks.
func (r *Root) OpenDir(name string) (*Root, error) {
	// Opened first, then what's at name looked at, never followed: a link
	// there, then or as it opened, makes them differ. Opened as name/.,
	// which only a folder's path is: os.Root opens what's at name as it is,
	// and a FIFO there would hold the open until a writer came, while a
	// FIFO on the way fails at once (ENOTDIR).
	sub, err := r.root.OpenRoot(name + "/.")
	if err != nil {
		return nil, err
	}
	opened, err1 := sub.Stat(".")
	there, err2 := r.root.Lstat(name)
	if err1 != nil || err2 != nil || !there.IsDir() || !os.SameFile(opened, there) {
		_ = sub.Close()
		return nil, fmt.Errorf("%s: %w", filepath.Join(r.root.Name(), name), ErrSwapped)
	}
	return &Root{root: sub}, nil
}

// ReadDir lists the root's own folder, sorted by name, each entry's type its own, never a
// link's target's.
func (r *Root) ReadDir() ([]fs.DirEntry, error) { return fs.ReadDir(r.root.FS(), ".") }

// ReadDirN lists at most n entries of the root's own folder, in the
// folder's order, as os.File's ReadDir(n) does, each entry's type its own,
// so a folder a VM filled is read no further than its caller needs. It
// reads the folder through the root's descriptor (Dir), never its name.
func (r *Root) ReadDirN(n int) ([]fs.DirEntry, error) {
	d, err := r.Dir()
	if err != nil {
		return nil, err
	}
	defer func() { _ = d.Close() }()
	es, err := d.ReadDir(n)
	if errors.Is(err, io.EOF) {
		err = nil
	}
	return es, err
}

// Stat is what the root's own folder is, as it was opened.
func (r *Root) Stat() (fs.FileInfo, error) { return r.root.Stat(".") }

// FS is the root as an fs.FS: Open opens regular files, following links in the root (Follow),
// and folders, never through a link at the name's end, for Walk to list a batch at a time; Stat
// and ReadDir read what's there, opening no file.
func (r *Root) FS() fs.FS { return rootFS{r} }

type rootFS struct{ r *Root }

func (f rootFS) Open(name string) (fs.File, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrInvalid}
	}
	if fi, err := f.r.root.Lstat(filepath.FromSlash(name)); err == nil && fi.IsDir() {
		return f.openDir(name, fi)
	}
	file, err := f.r.Open(filepath.FromSlash(name), Opts{Follow: true})
	if err != nil {
		return nil, err
	}
	return file.File, nil
}

// openDir opens the folder at name, which Lstat found to be fi, and fails unless what it opened
// is that folder (ErrSwapped), without waiting on a FIFO put in its place (noBlock). os.Root
// follows a link at the name's end within the root whatever the flags, so the SameFile check
// is what refuses a link put in its place since.
func (f rootFS) openDir(name string, fi fs.FileInfo) (fs.File, error) {
	d, err := f.r.root.OpenFile(filepath.FromSlash(name), os.O_RDONLY|noBlock|noFollow, 0)
	if err != nil {
		return nil, err
	}
	if got, err := d.Stat(); err != nil || !os.SameFile(fi, got) {
		_ = d.Close()
		return nil, &fs.PathError{Op: "open", Path: name, Err: ErrSwapped}
	}
	return d, nil
}

func (f rootFS) Stat(name string) (fs.FileInfo, error) { return fs.Stat(f.r.root.FS(), name) }

func (f rootFS) ReadDir(name string) ([]fs.DirEntry, error) { return fs.ReadDir(f.r.root.FS(), name) }
