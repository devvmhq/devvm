package build

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/pinned"
	"github.com/devvmhq/devvm/internal/state"
)

// shareEntry is a package list's entry of name, its file's SHA-256 sum.
func shareEntry(name, sum string) string {
	return "Package: " + name + "\nVersion: 1\nArchitecture: arm64\nFilename: pool/main/" + name + "_1_arm64.deb\nSize: 4\nSHA256: " + sum + "\n"
}

// shareFixture is a pin's two package lists in the store, and the package
// cache: three packages the lists name, a, b and c, of which a and c are
// cached, c's bytes not its name's; and d, cached, which no list names.
// It returns the pin's files, as files gives them, and each package's
// SHA-256.
func shareFixture(t *testing.T, d paths.Dirs) ([]snapshotFile, map[string]string) {
	t.Helper()
	sums := map[string]string{}
	for _, n := range []string{"a", "b", "c", "d"} {
		sums[n] = sha256Of([]byte(n + "123"))
	}
	lists := [][]byte{
		[]byte(shareEntry("a", sums["a"]) + "\n" + shareEntry("b", sums["b"]) + "\n"),
		// The same package in a second list is shared once.
		[]byte(shareEntry("c", sums["c"]) + "\n" + shareEntry("a", sums["a"]) + "\n"),
	}
	s := snapshotPins{Builds{&Env{Dirs: d}}}
	files := []snapshotFile{{path: "dists/resolute/InRelease", sum: "x", size: -1}}
	for i, l := range lists {
		if err := s.keepFile(l); err != nil {
			t.Fatal(err)
		}
		files = append(files, snapshotFile{path: "dists/" + []string{"resolute", "resolute-updates"}[i] + "/main/binary-arm64/Packages", sum: sha256Of(l), size: int64(len(l))})
	}
	if err := os.MkdirAll(d.Packages(), 0o700); err != nil {
		t.Fatal(err)
	}
	for n, data := range map[string]string{"a": "a123", "c": "c999", "d": "d123"} {
		if err := os.WriteFile(d.PackageFile(sums[n]), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return files, sums
}

// A recording's share of the package cache holds exactly the cached
// packages whose SHA-256 the pin's lists name, each linked and hashed
// again, and their entries as the lists have them with only Filename:
// naming the linked file; a cached file whose bytes aren't its name's is
// left out and named in the run log, and a file the lists don't name is
// never there. Anyone in the build VM can read it, apt's own user too.
func TestPackageShare(t *testing.T) {
	// Whatever the umask, as a strict one takes bits off a new file's mode.
	old := syscall.Umask(0o077)
	t.Cleanup(func() { syscall.Umask(old) })
	d := paths.Dirs{Data: t.TempDir()}
	files, sums := shareFixture(t, d)
	var log bytes.Buffer
	share, err := packageShare(t.Context(), d, &msg.Fake{Log: &log}, files)
	if err != nil || share == nil {
		t.Fatalf("%v, %v", share, err)
	}
	entries, err := os.ReadDir(share.Dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if want := []string{sums["a"] + ".deb", "Packages"}; !slices.Equal(names, want) {
		t.Errorf("the share holds %q, want %q", names, want)
	}
	idx, err := os.ReadFile(filepath.Join(share.Dir, "Packages"))
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(shareEntry("a", sums["a"]), "Filename: pool/main/a_1_arm64.deb\n", "", 1) + "Filename: ./" + sums["a"] + ".deb\n\n"
	if string(idx) != want {
		t.Errorf("its Packages:\n%s\nwant:\n%s", idx, want)
	}
	if !strings.Contains(log.String(), d.PackageFile(sums["c"])+" in devvm's package cache isn't used") {
		t.Errorf("c's bytes weren't named: %q", log.String())
	}
	for name, mode := range map[string]fs.FileMode{share.Dir: 0o755, filepath.Join(share.Dir, "Packages"): 0o644, filepath.Join(share.Dir, sums["a"]+".deb"): 0o444} {
		if fi, err := os.Stat(name); err != nil || fi.Mode().Perm() != mode {
			t.Errorf("%s: %v, %v, want %o", name, fi.Mode(), err, mode)
		}
	}
	// The cache's own files stay as they were: only the share goes.
	share.Close()
	if _, err := os.Stat(share.Dir); !os.IsNotExist(err) {
		t.Errorf("the share stayed: %v", err)
	}
	for _, n := range []string{"a", "c", "d"} {
		if _, err := os.Stat(d.PackageFile(sums[n])); err != nil {
			t.Errorf("%s left the cache: %v", n, err)
		}
	}
}

// No share is made when the cache holds none of the lists' packages, nor
// when it's empty.
func TestPackageShareNone(t *testing.T) {
	d := paths.Dirs{Data: t.TempDir()}
	files, sums := shareFixture(t, d)
	if err := os.Remove(d.PackageFile(sums["a"])); err != nil {
		t.Fatal(err)
	}
	if share, err := packageShare(t.Context(), d, &msg.Fake{}, files); err != nil || share != nil {
		t.Errorf("only an unusable file and one no list names: %v, %v", share, err)
	}
	if err := os.RemoveAll(d.Packages()); err != nil {
		t.Fatal(err)
	}
	if share, err := packageShare(t.Context(), d, &msg.Fake{}, files); err != nil || share != nil {
		t.Errorf("no cache: %v, %v", share, err)
	}
	if entries, _ := os.ReadDir(d.Packages()); len(entries) != 0 {
		t.Errorf("left %v", entries)
	}
}

// gc deletes a share that a killed build left, once it's old, but never
// one a build still running holds, nor a new one.
func TestRemoveOldShares(t *testing.T) {
	d := paths.Dirs{Data: t.TempDir()}
	if err := os.MkdirAll(d.Packages(), 0o700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * takenAge)
	running, err := pinned.OpenShare(&msg.Fake{}, d.Packages())
	if err != nil {
		t.Fatal(err)
	}
	defer running.Close()
	// What a killed build left holds no lock, and a new one isn't old.
	killed, err := os.MkdirTemp(d.Packages(), ".share-")
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := os.MkdirTemp(d.Packages(), ".share-")
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{running.Dir, killed} {
		if err := os.Chtimes(dir, old, old); err != nil {
			t.Fatal(err)
		}
	}
	if err := removeOldTaken(d); err != nil {
		t.Fatal(err)
	}
	for dir, stays := range map[string]bool{running.Dir: true, killed: false, fresh: true} {
		if _, err := os.Stat(dir); (err == nil) != stays {
			t.Errorf("%s: %v, want it kept %v", dir, err, stays)
		}
	}
}

// A pinned recording gets the cache's share, but devvm-basebuild's
// (NoShares), which takes every package from upstream; a replay and a
// legacy base get none.
func TestBasePackagesShare(t *testing.T) {
	for name, c := range map[string]struct {
		noShares, replay, legacy bool
		shared                   bool
	}{
		"a recording":       {shared: true},
		"devvm-basebuild's": {noShares: true},
		"a replay":          {replay: true},
		"a legacy base's":   {legacy: true},
	} {
		t.Run(name, func(t *testing.T) {
			st := newSlimTest(t)
			if err := st.build(t); err != nil {
				t.Fatal(err)
			}
			key, err := st.b.Key(image.Base)
			if err != nil {
				t.Fatal(err)
			}
			if !c.replay {
				if err := state.RemovePackageSet(st.b.Dirs, key); err != nil {
					t.Fatal(err)
				}
			}
			st.b.NoShares = c.noShares
			pin, err := state.ReadSnapshotPin(st.b.Dirs)
			if err != nil {
				t.Fatal(err)
			}
			at := &pin
			if c.legacy {
				at = nil
			}
			pk, err := snapshotPins{Builds{st.b}}.basePackages(t.Context(), key, at)
			if err != nil {
				t.Fatal(err)
			}
			defer pk.close()
			if got := pk.spec.Dir != "" && pk.share != nil; got != c.shared {
				t.Errorf("shared %v, want %v", got, c.shared)
			}
		})
	}
}
