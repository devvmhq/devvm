package platform

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// A file its owner locked, as Finder's Locked does, is copied without its
// lock, so the copy gets its mode and can be deleted, and Unlock lets the
// file itself be deleted.
func TestLockedFile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "src")
	if err := os.WriteFile(p, []byte("skill"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := unix.Chflags(p, userImmutable); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Chflags(p, 0) })
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	f, err := root.Open("src")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if err := CloneFileIn(root, "dst", f, 0o700); err != nil {
		t.Fatal(err)
	}
	if got, err := root.ReadFile("dst"); err != nil || string(got) != "skill" {
		t.Errorf("the copy %q, %v", got, err)
	}
	if err := root.Remove("dst"); err != nil {
		t.Errorf("the copy is locked: %v", err)
	}
	if err := root.Remove("src"); err == nil {
		t.Fatal("the file wasn't locked")
	}
	if err := Unlock(f); err != nil {
		t.Fatal(err)
	}
	if err := root.Remove("src"); err != nil {
		t.Errorf("unlocked: %v", err)
	}
}
