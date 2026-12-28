package state

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/safefile"
	"github.com/devvmhq/devvm/internal/skiptest"
)

// Temporary work gets a folder or a file of its own in Dirs.Temp, the
// user's alone, which is made (0700) when it's missing and keeps its mode
// when it's there, as a TMPDIR of the user's does.
func TestMkdirTemp(t *testing.T) {
	made := paths.Dirs{Temp: filepath.Join(t.TempDir(), "data", "tmp")}
	there := paths.Dirs{Temp: filepath.Join(t.TempDir(), "T")}
	if err := os.Mkdir(there.Temp, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(there.Temp, 0o750); err != nil { //nolint:gosec // the test's own folder
		t.Fatal(err)
	}
	for _, tc := range []struct {
		d    paths.Dirs
		mode os.FileMode
	}{{made, 0o700}, {there, 0o750}} {
		dir, err := MkdirTemp(tc.d, "devvm-x.")
		if err != nil {
			t.Fatal(err)
		}
		f, err := CreateTemp(tc.d, "devvm-y-*")
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		for path, want := range map[string]os.FileMode{tc.d.Temp: os.ModeDir | tc.mode, dir: os.ModeDir | 0o700, f.Name(): 0o600} {
			if fi, err := os.Stat(path); err != nil || fi.Mode() != want {
				t.Errorf("%s: %v, want %v (%v)", path, fi.Mode(), want, err)
			}
		}
		if filepath.Dir(dir) != tc.d.Temp || !strings.HasPrefix(filepath.Base(dir), "devvm-x.") {
			t.Errorf("the folder is %s, want devvm-x.… in %s", dir, tc.d.Temp)
		}
		if filepath.Dir(f.Name()) != tc.d.Temp || !strings.HasPrefix(filepath.Base(f.Name()), "devvm-y-") {
			t.Errorf("the file is %s, want devvm-y-… in %s", f.Name(), tc.d.Temp)
		}
	}
}

// A folder of temporary work goes whatever modes a VM left in it, and a
// link in it is deleted, never followed: what it leads to keeps its mode
// and its files.
func TestRemoveTemp(t *testing.T) {
	if os.Geteuid() == 0 {
		skiptest.Skip(t, skiptest.Root(), "it needs a folder of mode 0 to refuse it, and root deletes one as any other")
	}
	users := filepath.Join(t.TempDir(), "users")
	write(t, filepath.Join(users, "f"), "x")
	if err := os.Chmod(users, 0o750); err != nil { //nolint:gosec // the test's own folder
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "devvm-oci.1")
	shut := filepath.Join(dir, "vm", "shut")
	write(t, filepath.Join(shut, "in", "f"), "x")
	if err := os.Symlink(users, filepath.Join(shut, "link")); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{filepath.Join(shut, "in"), shut} {
		if err := os.Chmod(p, 0o000); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.RemoveAll(dir); err == nil {
		t.Fatal("os.RemoveAll deleted it, so this test shows nothing")
	}
	if err := RemoveTemp(t.Context(), dir); err != nil {
		t.Error(err)
	}
	if _, err := os.Lstat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("still there: %v", err)
	}
	if fi, err := os.Stat(users); err != nil || fi.Mode().Perm() != 0o750 || read(t, filepath.Join(users, "f")) != "x" {
		t.Errorf("what the link leads to: %v, %v", fi, err)
	}
	if err := RemoveTemp(t.Context(), dir); err != nil {
		t.Errorf("one that's gone: %v", err)
	}
}

// A folder of mode 0 below more folders than the walk enters stays, with
// the bound's error, as does any once ctx ends.
func TestRemoveTempBounds(t *testing.T) {
	if os.Geteuid() == 0 {
		skiptest.Skip(t, skiptest.Root(), "it needs a folder of mode 0 to refuse it, and root deletes one as any other")
	}
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	for _, tc := range []struct {
		name  string
		ctx   context.Context
		depth int
		want  error
	}{
		{"too deep", t.Context(), safefile.MaxDepth + 1, safefile.ErrTooMany},
		{"ended", ended, 1, context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "devvm-oci.1")
			// Names the image's code chose, which the error leaves out.
			shut := filepath.Join(dir, strings.Repeat("d/", tc.depth)+"chosen\nby the image")
			write(t, filepath.Join(shut, "f"), "x")
			if err := os.Chmod(shut, 0o000); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(shut, 0o700) }) //nolint:gosec // the test's own folder, made removable again
			if err := RemoveTemp(tc.ctx, dir); !errors.Is(err, tc.want) || !errors.Is(err, fs.ErrPermission) || strings.ContainsAny(err.Error(), "/\n") {
				t.Errorf("RemoveTemp = %q, want %v and why it's refused, and no path", err, tc.want)
			}
			if _, err := os.Lstat(shut); err != nil {
				t.Errorf("the folder it can't reach: %v", err)
			}
		})
	}
}

// Dirs with no Temp, or one that can't be made, fail, rather than put the
// work in /tmp as os.MkdirTemp does with no folder.
func TestMkdirTempFails(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, d := range []paths.Dirs{{}, {Temp: filepath.Join(file, "tmp")}} {
		if dir, err := MkdirTemp(d, "devvm-x."); err == nil {
			t.Errorf("Temp %q: made %s", d.Temp, dir)
			_ = os.RemoveAll(dir)
		}
		if f, err := CreateTemp(d, "devvm-y-*"); err == nil {
			t.Errorf("Temp %q: made %s", d.Temp, f.Name())
			_ = f.Close()
			_ = os.Remove(f.Name())
		}
	}
}
