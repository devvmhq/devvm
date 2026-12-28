package platform

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// keepFixture is a file src in a folder of its own, as a build's VM
// writes one, open as KeepChecked's caller opens it, and a kept folder
// beside it, where the file goes.
func keepFixture(t *testing.T, data string, perm os.FileMode) (src *os.File, from, kept string) {
	t.Helper()
	from = filepath.Join(t.TempDir(), "disk.raw")
	if err := os.WriteFile(from, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(from, perm); err != nil {
		t.Fatal(err)
	}
	src, err := os.Open(from) //nolint:gosec // the test's own file
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = src.Close() })
	return src, from, t.TempDir()
}

// KeepChecked puts the checked file at to, with its bytes and mode; it
// never replaces what's at to, which it leaves as it was; and it keeps
// only a regular file that's open.
func TestKeepChecked(t *testing.T) {
	src, from, kept := keepFixture(t, "ext4", 0o640)
	to := filepath.Join(kept, "disk.raw")
	if err := KeepChecked(src, from, to); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(to) //nolint:gosec // the test's own file
	if fi, serr := os.Lstat(to); err != nil || string(got) != "ext4" || serr != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o640 {
		t.Errorf("kept %q, %v, %v, %v", got, err, fi, serr)
	}

	src, from, kept = keepFixture(t, "new", 0o600)
	to = filepath.Join(kept, "disk.raw")
	if err := os.WriteFile(to, []byte("there"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := KeepChecked(src, from, to); err == nil {
		t.Error("replaced what was at to")
	}
	if got, err := os.ReadFile(to); err != nil || string(got) != "there" { //nolint:gosec // the test's own file
		t.Errorf("what was at to is %q, %v", got, err)
	}

	folder, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = folder.Close() }()
	to = filepath.Join(t.TempDir(), "kernel")
	if err := KeepChecked(folder, folder.Name(), to); err == nil {
		t.Error("kept a folder")
	}
	if _, err := os.Lstat(to); !os.IsNotExist(err) {
		t.Errorf("a folder left %s: %v", to, err)
	}

	// A file that's closed can't be checked, so it isn't kept.
	src, from, kept = keepFixture(t, "ext4", 0o600)
	if err := src.Close(); err != nil {
		t.Fatal(err)
	}
	to = filepath.Join(kept, "disk.raw")
	if err := KeepChecked(src, from, to); !errors.Is(err, os.ErrClosed) {
		t.Errorf("a closed file: %v, want ErrClosed", err)
	}
	if _, err := os.Lstat(to); !os.IsNotExist(err) {
		t.Errorf("a closed file left %s: %v", to, err)
	}
}
