package vm

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/backend/backendtest"
	"github.com/devvmhq/devvm/internal/build"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/skiptest"
)

// tempEntries makes a folder with a file in it and a file in dir, each a
// day old and new, and returns the old ones' paths, sorted.
func tempEntries(t *testing.T, dir string, now time.Time) []string {
	t.Helper()
	old, fresh := now.Add(-tempAge), now.Add(-tempAge+time.Minute)
	for name, at := range map[string]time.Time{"devvm-oci.1": old, "devvm-oci.2": fresh} {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
		// What's in a folder doesn't make it new.
		if err := os.WriteFile(filepath.Join(path, "disk.raw"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}
	for name, at := range map[string]time.Time{"devvm-seed-index-1": old, "devvm-seed-index-2": fresh} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}
	return []string{filepath.Join(dir, "devvm-oci.1"), filepath.Join(dir, "devvm-seed-index-1")}
}

// entryNames are the names of what dir holds, sorted.
func entryNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

// devvm gc deletes what killed runs left in devvm's own folder for
// temporary work, folders and files a day old, and nothing newer, nor
// anything in the user's TMPDIR.
func TestStaleTemp(t *testing.T) {
	root := t.TempDir()
	d := paths.Dirs{Data: filepath.Join(root, "data"), Temp: filepath.Join(root, "T")}
	now := time.Now()
	want := tempEntries(t, d.DefaultTemp(), now)
	tempEntries(t, d.Temp, now)
	s, err := FindStaleTemp(d, now)
	if err != nil || !slices.Equal(s.Paths, want) || s.Size <= 0 {
		t.Fatalf("FindStaleTemp = %+v, %v, want %q", s, err, want)
	}
	if s.Total <= s.Size {
		t.Errorf("Total = %d, want more than the old entries' %d", s.Total, s.Size)
	}
	p := GCPlan{Temp: s}
	if p.Empty() {
		t.Error("the plan is empty")
	}
	p.cache = build.Images{Env: &build.Env{Dirs: d, Backend: backendtest.New("fake", backend.Caps{})}}
	done, err := p.Apply(t.Context())
	if err != nil || done.Temp != 2 {
		t.Errorf("Apply = %+v, %v, want 2 deleted", done, err)
	}
	if got := entryNames(t, d.DefaultTemp()); !slices.Equal(got, []string{"devvm-oci.2", "devvm-seed-index-2"}) {
		t.Errorf("left %q", got)
	}
	if got := entryNames(t, d.Temp); len(got) != 4 {
		t.Errorf("TMPDIR has %q, want all four", got)
	}
}

// gc deletes a folder whatever modes a conversion's VM left in it, and one
// it can't delete stays, saying why, and keeps it from nothing else.
func TestRemoveStaleTemp(t *testing.T) {
	if os.Geteuid() == 0 {
		skiptest.Skip(t, skiptest.Root(), "it needs a folder it can't delete, and root deletes one of any mode, in a folder of any mode")
	}
	root := t.TempDir()
	mode := func(path string, m os.FileMode) {
		t.Helper()
		if err := os.Chmod(path, m); err != nil {
			t.Fatal(err)
		}
	}
	shut, held, plain := filepath.Join(root, "a", "shut"), filepath.Join(root, "held"), filepath.Join(root, "plain")
	for _, dir := range []string{shut, filepath.Join(held, "x"), plain} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "f"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	mode(shut, 0)
	// Its folder takes no change, so nothing in it goes.
	mode(held, 0o500)
	t.Cleanup(func() { _ = os.Chmod(held, 0o700) }) //nolint:gosec // the test's own folder, made removable again
	kept := filepath.Join(held, "x")
	n, why, err := StaleTemp{Paths: []string{filepath.Dir(shut), kept, plain}}.remove(t.Context())
	if err != nil || n != 2 || len(why) != 1 || why[0].ID() != "temp_kept" || why[0].Value("path") != kept ||
		!strings.Contains(why[0].Value("reason"), syscall.EACCES.Error()) {
		t.Errorf("deleted %d, kept %v, %v, want 2 and %s kept, as it's refused", n, why, err, kept)
	}
	// Interrupted, it ends there, blaming no folder.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if n, why, err := (StaleTemp{Paths: []string{kept}}).remove(ctx); n != 0 || len(why) != 0 || !errors.Is(err, context.Canceled) {
		t.Errorf("interrupted: deleted %d, kept %v, %v", n, why, err)
	}
	if got := entryNames(t, root); !slices.Equal(got, []string{"held"}) {
		t.Errorf("left %q", got)
	}
}

// With no folder for temporary work there's nothing to delete, and one
// that's a link to a folder of the user's isn't devvm's to clean.
func TestStaleTempNotDevvms(t *testing.T) {
	root := t.TempDir()
	d := paths.Dirs{Data: filepath.Join(root, "data")}
	now := time.Now()
	if s, err := FindStaleTemp(d, now); err != nil || len(s.Paths) != 0 {
		t.Errorf("none there: %+v, %v", s, err)
	}
	users := filepath.Join(root, "users")
	tempEntries(t, users, now)
	if err := os.MkdirAll(d.Data, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(users, d.DefaultTemp()); err != nil {
		t.Fatal(err)
	}
	if s, err := FindStaleTemp(d, now); err != nil || len(s.Paths) != 0 {
		t.Errorf("a link: %+v, %v", s, err)
	}
}
