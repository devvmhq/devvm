package pinned

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/platform"
)

// Share is a build's own folder of cached files, which its VM mounts
// read-only: each a link to a file of a cache of devvm's, checked as it's
// linked, so a build sees only files whose bytes are what their names say.
// Both of devvm's caches of what builds fetch make one: this package's of
// pinned downloads, and internal/build's of Ubuntu's packages. Every file
// and the folder itself can be read by anyone in the VM, as apt reads the
// packages' as its own user; the folders above them on the host are the
// user's alone.
type Share struct {
	Dir string
	// LinksOnly leaves out a file that can't be hard-linked, rather than
	// copy it, for a cache whose share must cost no room: the package
	// cache's, where a build can name thousands of files.
	LinksOnly bool
	link      func(src, dst string) error // os.Link, which tests replace; nil for it
	unlock    func()                      // lets go of its lock; nil for none held
	remove    func()                      // takes its cleanup off the run's
}

// OpenShare makes a build's share in root, a cache's folder, by its real
// path, which is what the backend mounts, and holds its lock until Close,
// so gc tells a share in use from one that a killed build left (InUse),
// whatever its age. An interrupted run deletes it. A lock it can't take is
// named in r's run log, and the share is used without one.
func OpenShare(r msg.Reporter, root string) (*Share, error) {
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(root, sharePrefix)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, 0o755); err != nil { //nolint:gosec // G302: in a folder of the user's alone, read in the build VM by apt's own user
		_ = os.Remove(dir)
		return nil, err
	}
	s := &Share{Dir: dir, remove: r.AddCleanup(func(context.Context) { _ = os.RemoveAll(dir) })}
	unlock, ok, err := platform.TryLockDir(dir)
	if ok {
		s.unlock = unlock
	} else {
		_, _ = io.WriteString(r.LogWriter(), "devvm: a build's share of devvm's cache has no lock: "+errString(err)+"\n")
	}
	return s, nil
}

// errString is err's text, "" for nil.
func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// Link puts src, a cached file, in the share as name, once its bytes are
// what want says: their checksum, or the bundle of its commit
// (COMMIT.bundle). src is made readable by anyone, as the share's link is
// the same file; its folder keeps it the user's. A link that fails, as on
// a disk with no hard links, or while another build's take puts the same
// file in its place (Linux links no file whose last name has just gone,
// but opens it), is a copy instead, unless LinksOnly. A file that can't be
// linked or checked isn't left in the share.
func (s *Share) Link(ctx context.Context, src, name, want string) error {
	// Used now, so gc leaves it while this build may yet record it.
	now := time.Now()
	_ = os.Chtimes(src, now, now)
	_ = os.Chmod(src, 0o444) //nolint:gosec // G302: see Link's comment
	dst := filepath.Join(s.Dir, name)
	link := s.link
	if link == nil {
		link = os.Link
	}
	err := link(src, dst)
	if err != nil && !s.LinksOnly {
		err = copyFile(ctx, src, dst)
	}
	if err == nil {
		err = check(ctx, dst, want)
	}
	if err != nil {
		_ = os.Remove(dst)
	}
	return err
}

// Close deletes the share and lets go of its lock. The files it links
// stay cached.
func (s *Share) Close() {
	_ = os.RemoveAll(s.Dir)
	if s.unlock != nil {
		s.unlock()
		s.unlock = nil
	}
	s.remove()
}

// InUse reports whether a build still running has the share at path, whose
// lock it holds, though it began long ago.
func InUse(path string) bool {
	unlock, ok, err := platform.TryLockDir(path)
	if ok {
		unlock()
	}
	return err == nil && !ok
}

// IsShare reports whether name, an entry of a cache's folder, is a build's
// share.
func IsShare(name string) bool { return strings.HasPrefix(name, sharePrefix) }
