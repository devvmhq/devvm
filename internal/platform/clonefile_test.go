package platform

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// A clone or copy made in a root has the open file's bytes and the mode
// asked for, replaces nothing, and never goes through a link out of the
// root; a folder isn't a file to clone.
func TestCloneFileIn(t *testing.T) {
	dir, out := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "src"), []byte("skill"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(out, filepath.Join(dir, "out")); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	src, err := root.Open("src")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = src.Close() }()
	if err := CloneFileIn(root, "dst", src, 0o755); err != nil {
		t.Fatal(err)
	}
	got, err := root.ReadFile("dst")
	if fi, serr := root.Stat("dst"); err != nil || string(got) != "skill" || serr != nil || fi.Mode().Perm() != 0o755 {
		t.Errorf("the clone %q, %v, %v, %v", got, err, fi, serr)
	}
	if err := CloneFileIn(root, "dst", src, 0o600); err == nil {
		t.Error("replaced a file")
	}
	if err := CloneFileIn(root, "out/dst", src, 0o600); err == nil {
		t.Error("wrote through a link out of the root")
	}
	folder, err := root.Open(".")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = folder.Close() }()
	if err := CloneFileIn(root, "folder", folder, 0o600); err == nil {
		t.Error("cloned a folder")
	}
	if es, err := os.ReadDir(out); err != nil || len(es) != 0 {
		t.Errorf("outside the root: %v, %v", es, err)
	}
}

// Reflink clones a file, sharing nothing that a later write to the clone
// changes in the source, or fails and leaves no file where this file
// system makes none, never copying; and it takes neither a link nor a name
// that's taken.
func TestReflink(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "dst")
	data := bytes.Repeat([]byte("layers"), 50000)
	if err := os.WriteFile(src, data, 0o400); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(src, link); err != nil {
		t.Fatal(err)
	}
	if err := Reflink(link, filepath.Join(dir, "through"), 0o600); err == nil {
		t.Error("followed a link")
	}
	if err := Reflink(src, dst, 0o600); err != nil {
		if runtime.GOOS == "darwin" {
			t.Fatalf("APFS made no clone: %v", err)
		}
		if _, err := os.Lstat(dst); err == nil {
			t.Error("a failed clone left a file")
		}
		return
	}
	if fi, err := os.Stat(dst); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("the clone's mode: %v, %v", fi.Mode(), err)
	}
	if err := os.WriteFile(dst, []byte("changed"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(src); err != nil || !bytes.Equal(got, data) { //nolint:gosec // the test's own file
		t.Errorf("writing the clone changed its source: %v", err)
	}
	if err := Reflink(src, dst, 0o600); err == nil {
		t.Error("replaced a file")
	}
}

// A clone or copy has src's bytes and the mode asked for, and leaves src
// as it was when it's written; dst mustn't exist, and a link at src isn't
// followed.
func TestCloneFile(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "dst")
	data := bytes.Repeat([]byte("kernel"), 50000)
	if err := os.WriteFile(src, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := CloneFile(src, dst, 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(dst) //nolint:gosec // the test's own file
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("the clone: %v", err)
	}
	if fi, err := os.Stat(dst); err != nil || fi.Mode().Perm() != 0o644 {
		t.Errorf("its mode: %v %v", fi.Mode(), err)
	}
	if err := os.WriteFile(dst, []byte("changed"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(src); !bytes.Equal(got, data) { //nolint:gosec // the test's own file
		t.Error("writing the clone changed its source")
	}
	if err := CloneFile(src, dst, 0o644); err == nil {
		t.Error("replaced a file")
	}
	if runtime.GOOS == "windows" {
		return
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(src, link); err != nil {
		t.Fatal(err)
	}
	if err := CloneFile(link, filepath.Join(dir, "through"), 0o644); err == nil {
		t.Error("followed a link")
	}
	if err := copyFile(link, filepath.Join(dir, "copied"), 0o644); err == nil {
		t.Error("copied through a link")
	}
	if err := copyFile(src, filepath.Join(dir, "copied"), 0o600); err != nil {
		t.Errorf("a copy: %v", err)
	}
}
