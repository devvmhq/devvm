// Package state reads and writes the files devvm keeps its state in: each
// VM's state (vm.json), image and tool image records, rebuild counters and
// the cached --from digests.
//
// All of them are JSON only devvm writes (json.go): fields a reader
// doesn't know are ignored. Every write replaces the whole file atomically
// (a temporary file, then a rename), so a reader never sees half a file
// and reads take no lock; a VM's state changes under its lock (VM.Update). Files are private to the user (0600, or
// 0700 for a program devvm runs: WriteFileMode), and so are the folders
// devvm creates for them (0700: PrivateDir). Every file devvm writes
// whole goes through WriteFile or WriteFileMode, but for those of the
// packages that are the standard library only: internal/proxy's
// writeAtomic, and internal/daemon's pid and status files. A log a
// process writes as it runs, and a download, stream into their files.
package state

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/safefile"
)

// CorruptError is a state file devvm can't read: edited by hand, or damaged.
type CorruptError struct {
	Path   string
	Line   int // 1-based; 0 when the problem isn't on one line
	Reason string
	// Msg is the reason's message, after Reason, when a check gave one
	// (a value's: size_not_gib); the zero message when none did. It isn't
	// unwrapped, so a failure shows the file and line around it.
	Msg msg.M
}

func (e *CorruptError) Error() string { return e.Shown(msg.M.Text) }

// Shown is the error with its message as text shows it: the UI's Text,
// so names mode shows the message's names.
func (e *CorruptError) Shown(text func(msg.M) string) string {
	reason := e.Reason
	if e.Msg.ID() != "" {
		reason += text(e.Msg)
	}
	if e.Line == 0 {
		return fmt.Sprintf("%s: %s", e.Path, reason)
	}
	return fmt.Sprintf("%s:%d: %s", e.Path, e.Line, reason)
}

// MakePrivate makes devvm's data and config folders, and makes both the
// user's alone (mode 700) whatever mode they had, so nothing beneath them
// is open to others. Unlike PrivateDir, it follows a link there: where
// these two folders live is the user's choice, a dotfiles repo's say.
func MakePrivate(d paths.Dirs) error {
	for _, dir := range []string{d.Data, d.Config} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // a folder: owner-only with search
			return err
		}
	}
	return nil
}

// PrivateDir makes the folder path, with any folders above it that are
// missing, and makes it the user's alone (mode 700) whatever mode it had.
// Anything at path but a folder, a link to one included, is refused, so
// the mode is never set on what a link points to.
func PrivateDir(path string) error {
	if err := os.MkdirAll(path, 0o700); err != nil {
		return err
	}
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s isn't a folder", path)
	}
	if fi.Mode().Perm() != 0o700 {
		return os.Chmod(path, 0o700) //nolint:gosec // a folder: owner-only with search
	}
	return nil
}

// MkdirTemp makes a new folder for temporary work in d's folder for it
// (paths.Dirs.Temp), the user's alone (0700), named as os.MkdirTemp names
// one by pattern. d's folder is made when it's missing (0700), and one
// that's there keeps its mode, as TMPDIR's is the user's. The caller
// deletes the new folder, with RemoveTemp when a VM wrote in it; devvm gc
// deletes what a killed run left.
func MkdirTemp(d paths.Dirs, pattern string) (string, error) {
	if err := os.MkdirAll(d.Temp, 0o700); err != nil {
		return "", err
	}
	return os.MkdirTemp(d.Temp, pattern)
}

// CreateTemp makes a new file for temporary work, as MkdirTemp makes a
// folder, the user's alone (0600) and open for reading and writing.
func CreateTemp(d paths.Dirs, pattern string) (*os.File, error) {
	if err := os.MkdirAll(d.Temp, 0o700); err != nil {
		return nil, err
	}
	return os.CreateTemp(d.Temp, pattern)
}

// RemoveTemp deletes path, a folder or file of temporary work, and
// everything in it, as os.RemoveAll does, and when that fails, it makes
// each folder in it the user's to read, write and search and tries again:
// a --from image's own code runs as root in the VM that converts it, and
// a folder it left mode 000 would otherwise stay. That VM may still run,
// so the walk is safefile's: through a root at path, never out of it by a
// link nor held by a FIFO, of at most tempEntries entries, no deeper than
// safefile.MaxDepth, and until ctx ends. A tree past that stays, with an
// error, which never names what's in it, as the image's code chose those
// names, of any length (cause).
func RemoveTemp(ctx context.Context, path string) error {
	err := os.RemoveAll(path)
	if err == nil {
		return nil
	}
	if fi, lerr := os.Lstat(path); lerr != nil || !fi.IsDir() {
		return cause(err)
	}
	if cerr := os.Chmod(path, 0o700); cerr != nil { //nolint:gosec // a folder: owner-only with search
		return fmt.Errorf("making it yours: %w", cause(cerr))
	}
	root, rerr := safefile.OpenRoot(path)
	if rerr != nil {
		return fmt.Errorf("opening it: %w", cause(rerr))
	}
	defer func() { _ = root.Close() }()
	// Each folder before it's read, as the walk calls this first.
	werr := safefile.Walk(ctx, root.FS(), ".", &safefile.Bound{Max: tempEntries}, func(p string, e fs.DirEntry, err error) error {
		if err == nil && e.IsDir() {
			_ = root.ChmodDir(p, 0o700)
		}
		return nil // what it can't change or read fails the delete below
	})
	if err = cause(os.RemoveAll(path)); err != nil && werr != nil {
		return fmt.Errorf("%w (%w)", err, cause(werr))
	}
	return err
}

// cause is err without the path it names: "permission denied".
func cause(err error) error {
	if pe, ok := errors.AsType[*fs.PathError](err); ok {
		return pe.Err
	}
	return err
}

// tempEntries is how many entries RemoveTemp reads of a folder it makes
// the user's: many times what any of devvm's temporary work holds.
const tempEntries = 1 << 17

// WriteFile replaces path with data atomically, readable only by the
// user, creating its folder (0700) when it's missing.
func WriteFile(path string, data []byte) error { return writeFile(path, data) }

// WriteFileMode replaces path with data atomically, as WriteFile does, with
// mode's permissions: 0o700 for a program devvm runs.
func WriteFileMode(path string, data []byte, mode os.FileMode) error {
	return writeFileMode(path, data, mode.Perm())
}

// WriteFileIn replaces name, a path in root, with data atomically, with
// mode's permissions, as WriteFileMode does, making the folders on its way
// that aren't there (0700). Every step goes through root, so no link
// leads it out of root's folder, and a link at name itself is replaced,
// never followed.
func WriteFileIn(root *os.Root, name string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(name)
	if err := root.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("writing %s: %w", name, err)
	}
	tmp := filepath.Join(dir, "."+filepath.Base(name)+".tmp-"+rand.Text())
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:forbidigo // a new file, O_EXCL
	if err != nil {
		return fmt.Errorf("writing %s: %w", name, err)
	}
	return finishTemp(f, data, mode.Perm(), name, func() error { return root.Rename(tmp, name) }, func() error { return root.Remove(tmp) })
}

// PlaceReadOnly puts from, a finished file in devvm's own folders, at to,
// read-only (0444), once its bytes are on the disk: so a record of it,
// written after, never outlives them in a power cut. It can take as long
// as the disk needs for the whole file.
func PlaceReadOnly(from, to string) error {
	f, err := os.OpenFile(from, os.O_RDWR, 0) //nolint:forbidigo,gosec // devvm's new file, in its own folder, opened to sync it
	if err != nil {
		return err
	}
	err = f.Sync()
	if err == nil {
		err = f.Chmod(0o444)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(from, to)
}

// finishTemp is the end of every whole-file write: it writes data to f, a
// new temporary file of mode 600, gives it perm, syncs and closes it, and
// puts it in place (rename). On any failure it takes the temporary file
// out (remove) and names the file it was writing, name.
func finishTemp(f *os.File, data []byte, perm os.FileMode, name string, rename, remove func() error) error {
	_, err := f.Write(data)
	if err == nil && perm != 0o600 {
		err = f.Chmod(perm)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = rename()
	}
	if err != nil {
		_ = remove() // the write's own error is the one to name
		return fmt.Errorf("writing %s: %w", name, err)
	}
	return nil
}

// writeFile replaces path with data atomically, mode 600, creating its
// folder (0700) when it's missing.
func writeFile(path string, data []byte) error { return writeFileMode(path, data, 0o600) }

// writeFileMode replaces path with data atomically, mode perm, creating
// its folder when it's missing as PrivateDir does (0700). A folder there
// keeps its mode: some, ~/.ssh say, are the user's, or a link to one.
func writeFileMode(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if _, err := os.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
		if err := PrivateDir(dir); err != nil {
			return err
		}
	}
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name() // CreateTemp makes it 600
	return finishTemp(f, data, perm, path, func() error { return os.Rename(tmp, path) }, func() error { return os.Remove(tmp) })
}

// removeFile deletes path; a missing file is not an error.
func removeFile(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// checkName refuses a VM name or image key that isn't a plain file name.
func checkName(what, name string) error {
	if name == "" || strings.HasPrefix(name, ".") || strings.ContainsAny(name, `/\`) {
		return fmt.Errorf("invalid %s %q", what, name)
	}
	return nil
}
