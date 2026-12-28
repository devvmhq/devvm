package platform

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// On Linux the file is renamed, and what's renamed must be the file that
// was checked: one swapped in at from after src was opened is refused
// (ErrNotKept), and nothing is left at to.
func TestKeepCheckedSwapped(t *testing.T) {
	src, from, kept := keepFixture(t, "ext4", 0o600)
	if err := os.Remove(from); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(from, []byte("QFI\xfb"), 0o600); err != nil {
		t.Fatal(err)
	}
	to := filepath.Join(kept, "disk.raw")
	if err := KeepChecked(src, from, to); !errors.Is(err, ErrNotKept) {
		t.Errorf("a swapped file: %v, want ErrNotKept", err)
	}
	if _, err := os.Lstat(to); !os.IsNotExist(err) {
		t.Errorf("a swapped file left %s: %v", to, err)
	}
	// The file the VM left at from is taken away with the rename: what
	// matters is that it isn't kept.
	src, from, kept = keepFixture(t, "ext4", 0o600)
	to = filepath.Join(kept, "disk.raw")
	if err := KeepChecked(src, from, to); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(from); !os.IsNotExist(err) {
		t.Errorf("from is still there: %v", err)
	}
}

// On a file system with no RENAME_NOREPLACE, the file is linked at to and
// unlinked at from, as the same file, and what's at to already is never
// replaced: it and from stay as they were.
func TestLinkAway(t *testing.T) {
	src, from, kept := keepFixture(t, "ext4", 0o600)
	was, err := src.Stat()
	if err != nil {
		t.Fatal(err)
	}
	to := filepath.Join(kept, "disk.raw")
	if err := linkAway(from, to); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(to); err != nil || !os.SameFile(fi, was) {
		t.Errorf("to is %v, %v, want the file from was", fi, err)
	}
	if _, err := os.Lstat(from); !os.IsNotExist(err) {
		t.Errorf("from is still there: %v", err)
	}

	_, from, kept = keepFixture(t, "new", 0o600)
	to = filepath.Join(kept, "disk.raw")
	if err := os.WriteFile(to, []byte("there"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := linkAway(from, to); !errors.Is(err, os.ErrExist) {
		t.Errorf("a file at to: %v, want ErrExist", err)
	}
	for file, want := range map[string]string{to: "there", from: "new"} {
		if got, err := os.ReadFile(file); err != nil || string(got) != want { //nolint:gosec // the test's own file
			t.Errorf("%s is %q, %v, want %q", file, got, err, want)
		}
	}
}

// What's at to and isn't the checked file is ErrNotKept even when it can't
// be removed, as a folder with a file in it can't.
func TestMovedNotRemoved(t *testing.T) {
	src, _, kept := keepFixture(t, "ext4", 0o600)
	was, err := src.Stat()
	if err != nil {
		t.Fatal(err)
	}
	to := filepath.Join(kept, "disk.raw")
	if err := os.MkdirAll(filepath.Join(to, "in"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := moved(to, was); !errors.Is(err, ErrNotKept) {
		t.Errorf("a folder at to: %v, want ErrNotKept", err)
	}
}
