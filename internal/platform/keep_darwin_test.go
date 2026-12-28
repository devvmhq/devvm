package platform

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// On macOS what's kept is a clone of the checked descriptor: a write
// through a descriptor of the old file, as a process a build left in its
// sandbox could hold, doesn't reach it, and neither does a write to the
// old name.
func TestKeepCheckedClones(t *testing.T) {
	src, from, kept := keepFixture(t, "ext4", 0o600)
	held, err := os.OpenFile(from, os.O_WRONLY, 0) //nolint:gosec // the test's own file
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Close() }()
	to := filepath.Join(kept, "disk.raw")
	if err := KeepChecked(src, from, to); err != nil {
		t.Fatal(err)
	}
	if _, err := held.WriteAt([]byte("QFI\xfb"), 0); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(from, []byte("QFI\xfb"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(to); err != nil || string(got) != "ext4" { //nolint:gosec // the test's own file
		t.Errorf("kept %q, %v, want ext4", got, err)
	}
}

// A locked file, whose clone would be locked too, is kept by a copy from
// its descriptor, with its bytes and its mode, even after a read moved
// the descriptor's offset.
func TestKeepCheckedLocked(t *testing.T) {
	src, from, kept := keepFixture(t, "ext4", 0o640)
	if err := unix.Chflags(from, userImmutable); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Chflags(from, 0) })
	if _, err := src.Read(make([]byte, 2)); err != nil {
		t.Fatal(err)
	}
	to := filepath.Join(kept, "disk.raw")
	if err := KeepChecked(src, from, to); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(to) //nolint:gosec // the test's own file
	if fi, serr := os.Lstat(to); err != nil || string(got) != "ext4" || serr != nil || fi.Mode().Perm() != 0o640 {
		t.Errorf("kept %q, %v, %v, %v", got, err, fi, serr)
	}
	f, err := os.Open(to) //nolint:gosec // the test's own file
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if locked(f) {
		t.Error("the kept copy is locked")
	}
}
