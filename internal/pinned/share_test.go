package pinned

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/backend/backendtest"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
)

// A share is made in its cache's folder, which must be there, readable in
// the build VM and locked while it's open, so gc knows it's in use; an
// interrupted run deletes it, and so does Close, which lets go of the lock.
func TestOpenShare(t *testing.T) {
	if _, err := OpenShare(&msg.Fake{}, filepath.Join(t.TempDir(), "none")); err == nil {
		t.Error("a share in no folder")
	}
	var cleanup func(context.Context)
	removed := false
	r := &msg.Fake{OnCleanup: func(c func(context.Context)) func() { cleanup = c; return func() { removed = true } }}
	s, err := OpenShare(r, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(s.Dir); err != nil || fi.Mode().Perm() != 0o755 || !IsShare(filepath.Base(s.Dir)) || !InUse(s.Dir) {
		t.Errorf("the share: %v, %v, in use %v", fi, err, InUse(s.Dir))
	}
	cleanup(t.Context())
	if _, err := os.Stat(s.Dir); !os.IsNotExist(err) {
		t.Errorf("an interrupt left it: %v", err)
	}
	s.Close()
	if !removed || s.unlock != nil {
		t.Errorf("a closed share kept its cleanup (%v) or its lock (%v)", !removed, s.unlock != nil)
	}
	// A share that Close finds whole, in use until then, is deleted and its
	// lock let go.
	s, err = OpenShare(r, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if !InUse(s.Dir) {
		t.Error("an open share isn't in use")
	}
	s.Close()
	if _, err := os.Stat(s.Dir); !os.IsNotExist(err) || s.unlock != nil {
		t.Errorf("a closed share is there (%v) or locked (%v)", err, s.unlock != nil)
	}
}

// errString is an error's text, and nothing for none.
func TestErrString(t *testing.T) {
	if errString(nil) != "" || errString(errors.New("x")) != "x" {
		t.Errorf("%q, %q", errString(nil), errString(errors.New("x")))
	}
}

// A build's cache leaves its host the room the backend's floors keep: what
// it may write is the free space above them.
func TestNewCacheSpare(t *testing.T) {
	h := backendtest.New("fake", nil)
	c := NewCache(paths.Dirs{Data: t.TempDir()}, &msg.Fake{}, backend.Space{Free: func(string) (uint64, error) { return 1 << 50, nil }}, h)
	if n, err := c.Spare(t.TempDir()); err != nil || n != 1<<50-h.Floors().VM {
		t.Errorf("spare %d, %v", n, err)
	}
}

// Where a file can't be hard-linked, as on a file system without links, a
// share copies it, readable by anyone in the build VM as a link is, unless
// it links only, as the package cache's does: it then leaves the file out.
func TestShareWithoutLinks(t *testing.T) {
	// Whatever the umask, as a strict one takes bits off a new file's mode.
	old := syscall.Umask(0o077)
	t.Cleanup(func() { syscall.Umask(old) })
	for _, linksOnly := range []bool{false, true} {
		root := t.TempDir()
		src := filepath.Join(root, "file")
		if err := os.WriteFile(src, []byte("a"), 0o600); err != nil {
			t.Fatal(err)
		}
		s, err := OpenShare(&msg.Fake{}, root)
		if err != nil {
			t.Fatal(err)
		}
		s.LinksOnly = linksOnly
		s.link = func(string, string) error { return errors.New("no links here") }
		err = s.Link(t.Context(), src, "x", sum256("a"))
		fi, serr := os.Stat(filepath.Join(s.Dir, "x"))
		switch {
		case linksOnly && (err == nil || serr == nil):
			t.Errorf("links only: %v, and the share has it: %v", err, serr)
		case !linksOnly && (err != nil || serr != nil || fi.Mode().Perm() != 0o444):
			t.Errorf("a copy: %v, %v, %v", err, serr, fi)
		}
		s.Close()
	}
}
