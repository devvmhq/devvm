// Package gitrepo is devvm's own reads and writes of a git repo on the
// host that a VM can write: a VM writes its project's .git when it mounts
// the folder, a nested repo's through a parent folder's mount, and a VM
// of another Lima home is one devvm doesn't see. So devvm reads and
// changes such a repo itself, never by git working in it, for what it
// writes there: a remote (EditConfig, AddRemote, RemoveRemote), refs
// (UpdateRefs) and objects (WriteObject), each file opened beneath the
// repo's git dir or common dir, one folder at a time, never through a
// symbolic link (Dir), read only when it's a regular file within its cap,
// and written as git writes it: a new lock file beside it, made only when
// nothing is there (O_EXCL), then renamed over it, which replaces a link
// there rather than following it. git, which internal/hostgit runs, reads
// and adds to such a repo only through a Mirror (mirror.go), a bare repo
// of devvm's own; the copy into a --clone VM reads it in place, with
// hostgit's hardened commands.
package gitrepo

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/devvmhq/devvm/internal/hostgit"
	"github.com/devvmhq/devvm/internal/platform"
	"github.com/devvmhq/devvm/internal/safefile"
)

var (
	// ErrReftable is OpenRepo's error for a repo whose refs are a reftable
	// (extensions.refStorage), which devvm doesn't write.
	ErrReftable = errors.New("the repo keeps its refs in a reftable")
	// ErrRefMoved is UpdateRefs' error for a ref that isn't what it was
	// when its update was planned, or whose name another ref's folder or
	// file takes.
	ErrRefMoved = errors.New("a ref changed since it was read")
)

// configMax is the most of a git config file devvm reads.
const configMax = 16 << 20

// Repo is a repo on the host that a VM may change, opened by its git dir
// and common dir (the same for a .git folder or a submodule's; a linked
// worktree's common dir is its main repo's .git), each a resolved path
// opened through no link (Dir).
type Repo struct {
	GitDir, Common string
	git, common    *safefile.Root
	// format is its object format, sha1 or sha256.
	format string
	// top is the folder the repo is in, the one above the first .git on
	// its common dir's way, or the common dir itself, a bare repo's: a
	// link of the repo's config or info/exclude is followed only to a file
	// in it (linked).
	top string
}

// FileError is a Repo's error for a file of its git dir that isn't a
// regular file of the repo's own, by its path: a FIFO, a device or a
// folder (safefile.ErrNotRegular), past its cap (safefile.ErrTooLong),
// swapped as it was opened (safefile.ErrSwapped), or a link that leads
// out of the repo (ErrOutside).
type FileError struct {
	Path string
	Err  error
}

func (e *FileError) Error() string { return e.Path + ": " + e.Err.Error() }

func (e *FileError) Unwrap() error { return e.Err }

// ErrOutside is a FileError's cause for a link that leads out of the
// repo's folder, or that can't be followed.
var ErrOutside = errors.New("a link that leads out of the repo")

// OpenRepo opens the repo whose git dir and common dir are gitDir and
// common, resolved paths, each opened through no link (Dir). It refuses
// one whose refs are a reftable (ErrReftable), and one whose config
// isn't a regular file of its own (FileError). Its caller closes it.
func OpenRepo(ctx context.Context, gitDir, common string) (*Repo, error) {
	r, err := openDirs(gitDir, common)
	if err != nil {
		return nil, err
	}
	cfg, err := r.Config()
	if err == nil {
		var refs string
		refs, err = configGet(ctx, cfg, "extensions.refStorage")
		if strings.EqualFold(refs, "reftable") {
			err = &FileError{Path: common, Err: ErrReftable}
		}
	}
	if err == nil {
		if f, _ := configGet(ctx, cfg, "extensions.objectFormat"); strings.EqualFold(f, "sha256") {
			r.format = "sha256"
		}
	}
	if err != nil {
		_ = r.Close()
		return nil, err
	}
	return r, nil
}

// openDirs opens the repo whose git dir and common dir are gitDir and
// common, as OpenRepo does, whatever its config holds. Its caller closes
// it.
func openDirs(gitDir, common string) (*Repo, error) {
	g, err := Dir(gitDir)
	if err != nil {
		return nil, err
	}
	c, err := Dir(common)
	if err != nil {
		_ = g.Close()
		return nil, err
	}
	r := &Repo{GitDir: gitDir, Common: common, git: g, common: c, format: "sha1", top: common}
	for d := common; d != filepath.Dir(d); d = filepath.Dir(d) {
		if filepath.Base(d) == ".git" {
			r.top = filepath.Dir(d)
			break
		}
	}
	return r, nil
}

// Close closes the repo's folders.
func (r *Repo) Close() error { return errors.Join(r.git.Close(), r.common.Close()) }

// Config is the repo's config file, its common dir's, as it is: empty when
// there's none. A link there is followed to a file in the repo's folder
// alone (linked).
func (r *Repo) Config() ([]byte, error) { return r.readLinked("config", configMax) }

// WorktreeConfig is the repo's worktree's config.worktree, in its git
// dir, as it is: empty when there's none. It's read through no link, only
// when it's a regular file of at most configMax.
func (r *Repo) WorktreeConfig() ([]byte, error) {
	b, err := r.readFile(true, "config.worktree", configMax)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return b, err
}

// Exclude is the repo's info/exclude, as Config reads its config.
func (r *Repo) Exclude() ([]byte, error) {
	return r.readLinked(filepath.Join("info", "exclude"), configMax)
}

// readLinked reads the file rel beneath the common dir, at most limit
// bytes, through a link that stays in the repo's folder (linked).
func (r *Repo) readLinked(rel string, limit int64) ([]byte, error) {
	dir, name, err := r.linked(rel)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	b, err := dir.Read(name, limit, safefile.Opts{})
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, nil
	case err != nil:
		return nil, &FileError{Path: filepath.Join(r.Common, rel), Err: err}
	}
	return b, nil
}

// linked is the folder, opened, and the name in it of the file rel
// beneath the common dir, as git reads it: a link there is followed, as
// git follows a config's, but only to a file in the repo's folder (top),
// its way resolved and then opened through no link (Dir), so a link out
// of the repo, or one swapped in on the way, is refused (ErrOutside).
func (r *Repo) linked(rel string) (*safefile.Root, string, error) {
	dir, err := within(r.common, filepath.Dir(rel), false)
	if err != nil {
		return nil, "", err
	}
	name := filepath.Base(rel)
	fi, err := dir.Lstat(name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return dir, name, nil // none yet: an edit makes it there
	case err != nil:
		_ = dir.Close()
		return nil, "", err
	case fi.Mode()&fs.ModeSymlink == 0:
		return dir, name, nil
	}
	_ = dir.Close()
	path := filepath.Join(r.Common, rel)
	target, err := filepath.EvalSymlinks(path)
	if err != nil || !strings.HasPrefix(target, r.top+string(filepath.Separator)) {
		return nil, "", &FileError{Path: path, Err: ErrOutside}
	}
	dir, err = Dir(filepath.Dir(target))
	if err != nil {
		return nil, "", &FileError{Path: path, Err: ErrOutside}
	}
	return dir, filepath.Base(target), nil
}

// configGet is key's last value in data (hostgit.ConfigOf), "" when it
// has none.
func configGet(ctx context.Context, data []byte, key string) (string, error) {
	out, err := hostgit.ConfigOf(ctx, data, "--get", key)
	if exitCode(err) == 1 { // not set
		return "", nil
	}
	return strings.TrimRight(string(out), "\n"), err
}

// exitCode is err's exit code, or -1 when it isn't a command's exit.
func exitCode(err error) int {
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		return exit.ExitCode()
	}
	return -1
}

// EditConfig changes the repo's config as edit says, given a copy of it
// to change, by its path, in a temp folder of devvm's own (with git config
// --file, Command's): the config is locked as git locks it (config.lock,
// made only when nothing's there), copied, edited, and the copy renamed
// over it, with the mode it had.
func (r *Repo) EditConfig(ctx context.Context, edit func(ctx context.Context, file string) error) error {
	dir, name, err := r.linked("config")
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	return EditConfigIn(ctx, dir, name, edit)
}

// EditConfigIn is EditConfig for the config file name in dir, a folder a
// VM can write that its caller opened through no link (Dir), such as a
// nested repo's .git.
func EditConfigIn(ctx context.Context, dir *safefile.Root, name string, edit func(ctx context.Context, file string) error) error {
	return rewrite(dir, name, configMax, func(data []byte) ([]byte, bool, error) {
		tmp, err := os.MkdirTemp("", "devvm-gitconfig-")
		if err != nil {
			return nil, false, err
		}
		defer func() { _ = os.RemoveAll(tmp) }()
		file := filepath.Join(tmp, "config")
		if err := os.WriteFile(file, data, 0o600); err != nil { //nolint:forbidigo // a new file in devvm's own new temp folder, removed after
			return nil, false, err
		}
		if err := edit(ctx, file); err != nil {
			return nil, false, err
		}
		edited, err := os.ReadFile(file) //nolint:gosec,forbidigo // devvm's own temp file, which only git config wrote
		return edited, true, err
	})
}

// rewrite changes the file name in dir as git does under its lock: the
// lock, name.lock, made first, only when nothing's there and through no
// link (O_EXCL), so a git that holds it makes this fail; then name read,
// under the lock, as a regular file of at most limit bytes (empty when
// it isn't there), so no one else's change made meanwhile is lost;
// change gives the new contents, written into the lock with name's mode,
// which is renamed over name once it's whole. A change that changes
// nothing leaves name as it is. The lock goes whatever happens.
func rewrite(dir *safefile.Root, name string, limit int64, change func(old []byte) ([]byte, bool, error)) error {
	lock := name + ".lock"
	f, err := dir.Create(lock, 0o600)
	if err != nil {
		return err
	}
	renamed := false
	defer func() {
		if !renamed {
			_ = f.Close()
			_ = dir.Remove(lock)
		}
	}()
	var old []byte
	mode := fs.FileMode(0o644)
	switch was, err := dir.Open(name, safefile.Opts{}); {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return err
	default:
		mode = was.Info.Mode().Perm()
		old, err = was.ReadAll(limit)
		_ = was.Close() // only read
		if err != nil {
			return err
		}
	}
	data, changed, err := change(old)
	if err != nil || !changed {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Chmod(mode)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = dir.Rename(lock, name)
	}
	renamed = err == nil
	return err
}

// Dir opens the folder at path, an absolute, resolved path, as a Root,
// through no symbolic link but the system's (platform.OpenNoLinks), so a
// link a VM put on the way since the path was resolved fails rather than
// leading elsewhere. Its caller closes it.
func Dir(path string) (*safefile.Root, error) {
	f, _, err := platform.OpenNoLinks(filepath.Clean(path))
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }() // only looked at
	opened, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !opened.IsDir() {
		return nil, fmt.Errorf("%s: %w", path, safefile.ErrSwapped)
	}
	root, err := safefile.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	if got, err := root.Stat(); err != nil || !os.SameFile(got, opened) {
		_ = root.Close()
		return nil, fmt.Errorf("%s: %w", path, safefile.ErrSwapped)
	}
	return root, nil
}

// within opens the folder rel beneath root, one folder at a time, never
// through a link (safefile.Root.OpenDir), making those missing when create.
// Its caller closes it.
func within(root *safefile.Root, rel string, create bool) (*safefile.Root, error) {
	at, err := root.OpenDir(".")
	if err != nil {
		return nil, err
	}
	if rel == "." || rel == "" {
		return at, nil
	}
	for part := range strings.SplitSeq(filepath.ToSlash(rel), "/") {
		if part == "" || part == "." || part == ".." {
			_ = at.Close()
			return nil, fmt.Errorf("%s: %w", rel, fs.ErrInvalid)
		}
		var next *safefile.Root
		if create {
			next, err = at.MakeDir(part, 0o755)
		} else {
			next, err = at.OpenDir(part)
		}
		_ = at.Close()
		if err != nil {
			return nil, err
		}
		at = next
	}
	return at, nil
}

// readIn reads the regular file rel beneath root, through no link, when
// it's at most limit bytes long: empty when it isn't there.
func readIn(root *safefile.Root, rel string, limit int64) ([]byte, error) {
	dir, err := within(root, filepath.Dir(rel), false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	b, err := dir.Read(filepath.Base(rel), limit, safefile.Opts{})
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return b, err
}

// readFile is readIn of rel beneath the repo's common dir, or its git dir
// (git), its error a FileError naming the file.
func (r *Repo) readFile(git bool, rel string, limit int64) ([]byte, error) {
	root, base := r.common, r.Common
	if git {
		root, base = r.git, r.GitDir
	}
	b, err := readIn(root, rel, limit)
	if err != nil {
		return nil, &FileError{Path: filepath.Join(base, rel), Err: err}
	}
	return b, nil
}

// tmpName is a new temp file's name, prefixed, as git names its own.
func tmpName(prefix string) string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return prefix + hex.EncodeToString(b)
}
