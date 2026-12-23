package sshagent

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/platform"
	"github.com/devvmhq/devvm/internal/redact"
	"github.com/devvmhq/devvm/internal/safefile"
)

// The names devvm 0.2.1 and older gave what they copied a key into:
// os.MkdirTemp's from "devvm-key.", and in that folder key or key.pub,
// which state.WriteFile wrote as os.CreateTemp's .key.tmp-* first. Both
// functions put a 32-bit number, in decimal, for the end. A private key
// was written once, but public ones went over each other in one folder, so
// key.pub can have the next one's temporary file beside it.
var (
	copyFolder   = regexp.MustCompile(`\Adevvm-key\.(0|[1-9][0-9]{0,9})\z`)
	privateFiles = regexp.MustCompile(`\A(key|\.key\.tmp-(0|[1-9][0-9]{0,9}))\z`)
	publicFiles  = regexp.MustCompile(`\A(key\.pub|\.key\.pub\.tmp-(0|[1-9][0-9]{0,9})|\.key\.pub\.tmp-(0|[1-9][0-9]{0,9})/key\.pub)\z`)
)

const (
	// copyAge is how old such a folder is before devvm looks at it: an
	// older devvm hands its copy to ssh-add well within it, and from then
	// on ssh-add's arguments name the folder.
	copyAge = time.Minute
	// processesWait is how long listing the processes may take.
	processesWait = 10 * time.Second
	// keptNamed is how many folders that stay get a message of their own: a
	// VM that mounts the temporary folder can make as many as it likes, and
	// they'd be named at each command. A copy that's deleted is always named,
	// as that's the only time the user hears of it.
	keptNamed = 5
)

// KeyCopies are the copies of SSH keys that older devvms left in the
// temporary folder when they were interrupted or killed: this devvm makes
// none. NewKeyCopies sets every field; tests change them.
type KeyCopies struct {
	Temp string
	// Processes returns every running process's arguments, a line each.
	Processes func(ctx context.Context) (string, error)
	msg.Reporter
}

// NewKeyCopies returns the copies in this run's temporary folder, the one
// an older devvm run the same way used. It prints through r.
func NewKeyCopies(r msg.Reporter) KeyCopies {
	return KeyCopies{Temp: os.TempDir(), Processes: processes, Reporter: r}
}

func processes(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, processesWait)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ps", "-A", "-ww", "-o", "command=").Output()
	return string(out), err
}

// Remove deletes the copies, and says of each one which key it was and
// whether anyone could read it, or that it couldn't delete it. It deletes
// only a folder with copyFolder's name that is the user's alone, isn't a
// link and holds just what an older devvm put there, regular files of the
// user's, and none that a running process names, such as the ssh-add of an
// older devvm that still asks for a passphrase. A folder that holds
// anything else stays, and so do they all when the processes can't be
// listed, and it says so, of the first keptNamed by name.
func (c KeyCopies) Remove(ctx context.Context) {
	root, err := safefile.OpenRoot(c.Temp)
	if err != nil {
		return // no temporary folder holds no copies
	}
	defer func() { _ = root.Close() }()
	names := oldCopies(root)
	if len(names) == 0 {
		return
	}
	procs, err := c.Processes(ctx)
	if ctx.Err() != nil {
		return
	}
	var kept []msg.M
	for _, name := range names {
		switch {
		case err != nil:
			kept = append(kept, msg.KeyCopyKept(filepath.Join(c.Temp, name), err.Error()).Because(err))
		case !strings.Contains(procs, name+"/"):
			kept = append(kept, c.remove(root, name)...)
		}
	}
	for _, m := range kept[:min(len(kept), keptNamed)] {
		c.Warn(m)
	}
	if more := len(kept) - keptNamed; more > 0 {
		c.Warn(msg.KeyCopiesKept(more, c.Temp))
	}
}

// oldCopies are the folders in root that may be an older devvm's (openCopy)
// and hold anything.
func oldCopies(root *safefile.Root) []string {
	entries, err := root.ReadDir()
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		if !copyFolder.MatchString(e.Name()) {
			continue
		}
		dir := openCopy(root, e.Name())
		if dir == nil {
			continue
		}
		if in, err := dir.ReadDir(); err == nil && len(in) > 0 {
			names = append(names, e.Name())
		}
		_ = dir.Close()
	}
	return names
}

// openCopy opens the folder name in root, or returns nil unless it's a
// folder, no link, of the user's alone that hasn't changed for copyAge.
func openCopy(root *safefile.Root, name string) *safefile.Root {
	dir, err := root.OpenDir(name)
	if err != nil {
		return nil // gone, a link, or another user's
	}
	fi, err := dir.Stat()
	if err != nil || fi.Mode().Perm() != 0o700 || !mine(fi) || time.Since(fi.ModTime()) < copyAge {
		_ = dir.Close()
		return nil
	}
	return dir
}

// remove deletes the folder name in root and the copy in it, as Remove
// says. The files go by their names in the folder that was checked, and
// the folder only once it's empty. One that another devvm deletes at the
// same time is that one's to name. It returns what says that the folder
// stays, if it does.
func (c KeyCopies) remove(root *safefile.Root, name string) []msg.M {
	dir := openCopy(root, name)
	if dir == nil {
		return nil
	}
	defer func() { _ = dir.Close() }()
	folder := filepath.Join(c.Temp, name)
	files, err := copyFiles(dir)
	var said func()
	if err == nil {
		said, err = c.deleted(dir, folder, files[0])
	}
	for i := 0; err == nil && i < len(files); i++ {
		err = dir.Remove(files[i])
	}
	switch {
	case errors.Is(err, fs.ErrNotExist): // another devvm's
	case errors.Is(err, errNotCopy):
		return []msg.M{msg.KeyCopyUnknown(folder)}
	case err != nil:
		return []msg.M{msg.KeyCopyKept(folder, err.Error()).Because(err)}
	default:
		_ = root.Remove(name) // empty: harmless where it stays
		said()
	}
	return nil
}

// errNotCopy is a folder that holds something else than an older devvm put
// there.
var errNotCopy = errors.New("not a copy of a key")

// copyFiles are the names of the files in dir, at least one, when they're
// just what an older devvm put there, else errNotCopy, or fs.ErrNotExist
// once another devvm deletes them.
func copyFiles(dir *safefile.Root) ([]string, error) {
	entries, err := dir.ReadDir()
	if err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, fs.ErrNotExist
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		fi, err := dir.Lstat(e.Name())
		if err != nil {
			return nil, err
		}
		if !fi.Mode().IsRegular() || !mine(fi) {
			return nil, errNotCopy
		}
		names = append(names, e.Name())
	}
	if all := strings.Join(names, "/"); !privateFiles.MatchString(all) && !publicFiles.MatchString(all) {
		return nil, errNotCopy
	}
	return names, nil
}

// deleted reads the copy file in dir, whose path is folder, and returns
// what says that it's deleted: which key it was, so the user can tell
// whether to make a new one, and whether it needs a passphrase. Of what
// the file holds, only a fingerprint is ever shown. Its only error is
// fs.ErrNotExist, once another devvm deleted the file.
func (c KeyCopies) deleted(dir *safefile.Root, folder, file string) (func(), error) {
	path := filepath.Join(folder, file)
	if publicFiles.MatchString(file) {
		return func() { c.Note(msg.KeyCopyDeletedPublic(path)) }, nil
	}
	data, err := dir.Read(file, maxKey, safefile.Opts{})
	if errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	key, err := readKey(redact.NewSecret(string(data))) // empty when it can't be read
	switch {
	case err != nil:
		return func() { c.Warn(msg.KeyCopyDeletedUnread(path)) }, nil //nolint:nilerr // the message says that it can't be read
	case key.locked:
		return func() { c.Note(msg.KeyCopyDeletedLocked(key.fingerprint, path)) }, nil
	}
	return func() { c.Warn(msg.KeyCopyDeletedPlain(key.fingerprint, path)) }, nil
}

// mine reports whether fi's file is this user's.
func mine(fi os.FileInfo) bool {
	uid, _, ok := platform.Owner(fi)
	return ok && int(uid) == os.Geteuid()
}
