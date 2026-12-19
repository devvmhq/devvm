package platform

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

func TestDiskUsage(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a")
	if err := os.WriteFile(a, make([]byte, 64<<10), 0o600); err != nil {
		t.Fatal(err)
	}
	one, err := DiskUsage(dir)
	if err != nil || one < 64<<10 {
		t.Fatalf("DiskUsage = %d, %v; want at least 64 KiB", one, err)
	}
	// A second link to it, and a symlink, take nothing more.
	if err := os.Link(a, filepath.Join(dir, "b")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/", filepath.Join(dir, "c")); err != nil {
		t.Fatal(err)
	}
	two, err := DiskUsage(dir)
	if err != nil || two > one+64<<10-1 {
		t.Errorf("with a hard link and a symlink: DiskUsage = %d, %v; want about %d", two, err, one)
	}
	if _, err := DiskUsage(filepath.Join(dir, "nope")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a missing path: err = %v, want fs.ErrNotExist", err)
	}
	// Du is the same, and 0 for a missing path.
	if got := Du(dir); got != two {
		t.Errorf("Du = %d, want %d", got, two)
	}
	if got := Du(filepath.Join(dir, "nope")); got != 0 {
		t.Errorf("Du of a missing path = %d", got)
	}
	if os.Geteuid() == 0 {
		return // root reads a folder of mode 0
	}
	// A folder it can't read hides only what's in it from Du, and fails
	// DiskUsage. It's walked first, so the rest is counted after it.
	shut := filepath.Join(dir, "0shut")
	if err := os.Mkdir(shut, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := DiskUsage(dir); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("a folder it can't read: err = %v, want fs.ErrPermission", err)
	}
	if got := Du(dir); got < two {
		t.Errorf("Du with a folder it can't read = %d, want at least %d", got, two)
	}
}
