package ubuntu

import (
	"bytes"
	"compress/gzip"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/fetch"
	"github.com/devvmhq/devvm/internal/ubuntu/ubuntutest"
)

// kernelList is a Packages list naming linux-image-generic at the ABI
// abi, which depends on that kernel, and the unsigned image's version,
// unless unsigned is false.
func kernelList(abi, version string, unsigned bool) string {
	s := "Package: linux-image-generic\nArchitecture: arm64\nVersion: " + strings.Replace(version, "-", ".", 1) +
		"\nDepends: linux-image-" + abi + "-generic (= " + version + "), linux-firmware\n\n" +
		"Package: linux-image-" + abi + "-generic\nVersion: " + version + "\n\n"
	if unsigned {
		s += "Package: linux-image-unsigned-" + abi + "-generic\nVersion: " + version + "\n\n"
	}
	return s + "Package: git\nVersion: 1:2.51.0-1ubuntu1\n"
}

// gzipped is s gzipped.
func gzipped(t *testing.T, s string) []byte {
	t.Helper()
	var b bytes.Buffer
	zw := gzip.NewWriter(&b)
	if _, err := zw.Write([]byte(s)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// liveArchive writes a made-up live archive into dir: each of the
// updates and security pockets with its InRelease, signed by k and dated
// date, and its main list for arm64, gzipped, as lists has it.
func liveArchive(t *testing.T, dir string, k ubuntutest.Key, date time.Time, lists map[string]string) {
	t.Helper()
	for _, suite := range kernelSuites() {
		gz := gzipped(t, lists[suite])
		d := filepath.Join(dir, "dists", suite)
		if err := os.MkdirAll(filepath.Join(d, "main", "binary-arm64"), 0o750); err != nil {
			t.Fatal(err)
		}
		in := k.InRelease(suite, date, map[string][]byte{"main/binary-arm64/Packages.gz": gz})
		for name, data := range map[string][]byte{"InRelease": in, "main/binary-arm64/Packages.gz": gz} {
			if err := os.WriteFile(filepath.Join(d, name), data, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// kernelFinder is a Finder for arm64 that trusts k as Ubuntu's archive
// key.
func kernelFinder(t *testing.T, k ubuntutest.Key) *Finder {
	t.Helper()
	return &Finder{Arch: "arm64", Assets: keyFS(k.Keyring), Client: NewClient(fetch.Net{}), Now: func() time.Time { return time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC) }}
}

// The daily check finds the newest kernel linux-image-generic depends on
// across the pockets with updates: its unsigned image's version, or the
// signed one's when there's none. A pocket dated before notBefore is
// skipped; an archive that names none, a list that isn't its InRelease's
// and a signature that isn't Ubuntu's fail.
func TestFinderKernel(t *testing.T) {
	k := ubuntutest.NewKey()
	date := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for name, c := range map[string]struct {
		updates, security string
		notBefore         time.Time
		want              string
		err               error
	}{
		"in updates":       {kernelList("7.0.0-45", "7.0.0-45.45", true), kernelList("7.0.0-44", "7.0.0-44.44", true), time.Time{}, "7.0.0-45.45", nil},
		"in security":      {kernelList("7.0.0-44", "7.0.0-44.44", true), kernelList("7.0.0-46", "7.0.0-46.46", true), time.Time{}, "7.0.0-46.46", nil},
		"signed only":      {kernelList("7.0.0-45", "7.0.0-45.45", false), "", time.Time{}, "7.0.0-45.45", nil},
		"none":             {"Package: git\nVersion: 1\n", "", time.Time{}, "", ErrNoKernel},
		"older than known": {kernelList("7.0.0-45", "7.0.0-45.45", true), "", date.Add(time.Hour), "", ErrNoKernel},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			liveArchive(t, dir, k, date, map[string]string{Series + "-updates": c.updates, Series + "-security": c.security})
			got, err := kernelFinder(t, k).Kernel(t.Context(), "file://"+dir, c.notBefore)
			if got != c.want || !errors.Is(err, c.err) {
				t.Errorf("Kernel = %q, %v; want %q, %v", got, err, c.want, c.err)
			}
		})
	}
	// A list that isn't the one its InRelease names.
	dir := t.TempDir()
	liveArchive(t, dir, k, date, map[string]string{Series + "-updates": kernelList("7.0.0-45", "7.0.0-45.45", true)})
	list := filepath.Join(dir, "dists", Series+"-updates", "main", "binary-arm64", "Packages.gz")
	if err := os.WriteFile(list, gzipped(t, kernelList("7.0.0-99", "7.0.0-99.99", true)), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := kernelFinder(t, k).Kernel(t.Context(), "file://"+dir, time.Time{}); err == nil {
		t.Errorf("took a list its InRelease doesn't name: %q", got)
	}
	// A pocket's InRelease that's another pocket's.
	dir = t.TempDir()
	liveArchive(t, dir, k, date, map[string]string{Series + "-updates": kernelList("7.0.0-45", "7.0.0-45.45", true)})
	sec := filepath.Join(dir, "dists", Series+"-security", "InRelease")
	upd := filepath.Join(dir, "dists", Series+"-updates", "InRelease")
	b, err := os.ReadFile(upd) //nolint:gosec // the test's own archive
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sec, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := kernelFinder(t, k).Kernel(t.Context(), "file://"+dir, time.Time{}); err == nil || !strings.Contains(err.Error(), "-updates's InRelease") {
		t.Errorf("another pocket's InRelease: %v", err)
	}
	// An InRelease that names no list for this architecture: none.
	dir = t.TempDir()
	for _, suite := range kernelSuites() {
		d := filepath.Join(dir, "dists", suite)
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
		in := k.InRelease(suite, date, map[string][]byte{"main/binary-amd64/Packages.gz": gzipped(t, "")})
		if err := os.WriteFile(filepath.Join(d, "InRelease"), in, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := kernelFinder(t, k).Kernel(t.Context(), "file://"+dir, time.Time{}); !errors.Is(err, ErrNoKernel) {
		t.Errorf("no list of its own: %v", err)
	}
	// An archive that isn't there.
	if _, err := kernelFinder(t, k).Kernel(t.Context(), "file://"+filepath.Join(dir, "gone"), time.Time{}); err == nil {
		t.Error("an archive that isn't there")
	}
	// A list that isn't gzip.
	if _, err := newestKernel([]byte("not gzip")); err == nil {
		t.Error("a list that isn't gzip")
	}
	// Two linux-image-generic in one list: the newer one's kernel.
	two := kernelList("7.0.0-44", "7.0.0-44.44", true) + "\n" + kernelList("7.0.0-45", "7.0.0-45.45", true)
	if v, err := newestKernel(gzipped(t, two)); err != nil || v != "7.0.0-45.45" {
		t.Errorf("two kernels: %q, %v", v, err)
	}
	// SnapshotBefore is the start of the hour before.
	if got := SnapshotBefore(time.Date(2026, 12, 1, 15, 42, 0, 0, time.UTC)); got != "20261201T140000Z" {
		t.Errorf("SnapshotBefore = %s", got)
	}
	// Another key's archive.
	dir = t.TempDir()
	liveArchive(t, dir, ubuntutest.NewKey(), date, map[string]string{Series + "-updates": kernelList("7.0.0-45", "7.0.0-45.45", true)})
	if got, err := kernelFinder(t, k).Kernel(t.Context(), "file://"+dir, time.Time{}); err == nil {
		t.Errorf("took another key's archive: %q", got)
	}
}

// LiveList gives one of a live pocket's lists in the gzip its InRelease
// names beside it, checked; a gzip that isn't that one, or an InRelease
// that names no gzip of the list, fails it.
func TestFinderLiveList(t *testing.T) {
	k := ubuntutest.NewKey()
	f := kernelFinder(t, k)
	suite, path := Series+"-updates", "main/binary-arm64/Packages"
	list := "Package: git\nVersion: 1:2.51.0-1ubuntu1\n"
	gz := gzipped(t, list)
	for name, c := range map[string]struct {
		lists   map[string][]byte // in the InRelease
		served  []byte            // the gzip at its path
		wantErr string
	}{
		"its list":        {map[string][]byte{path: []byte(list), path + ".gz": gz}, gz, ""},
		"another gzip":    {map[string][]byte{path: []byte(list), path + ".gz": gz}, gzipped(t, "Package: vim\n"), "isn't the list its InRelease names"},
		"no gzip of it":   {map[string][]byte{path: []byte(list)}, gz, "names no gzip of " + path},
		"over a week ago": {map[string][]byte{path: []byte(list), path + ".gz": gz}, gz, "over a week ago"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			d := filepath.Join(dir, "dists", suite)
			if err := os.MkdirAll(filepath.Join(d, "main", "binary-arm64"), 0o750); err != nil {
				t.Fatal(err)
			}
			date := f.Now().Add(-time.Hour)
			if name == "over a week ago" {
				date = f.Now().Add(-8 * 24 * time.Hour)
			}
			for n, data := range map[string][]byte{"InRelease": k.InRelease(suite, date, c.lists), path + ".gz": c.served} {
				if err := os.WriteFile(filepath.Join(d, n), data, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			r, err := f.LiveRelease(t.Context(), "file://"+dir, suite)
			var got []byte
			if err == nil {
				lists := r.ListsFor("arm64")
				if len(lists) != 1 {
					t.Fatalf("lists %v", lists)
				}
				got, err = f.LiveList(t.Context(), "file://"+dir, r, lists[0])
			}
			switch {
			case c.wantErr == "" && (err != nil || !bytes.Equal(got, gz)):
				t.Errorf("LiveList = %d bytes, %v; want its gzip", len(got), err)
			case c.wantErr != "" && (err == nil || !strings.Contains(err.Error(), c.wantErr)):
				t.Errorf("err = %v, want one with %q", err, c.wantErr)
			}
		})
	}
}

// The live archive is Ubuntu's ports archive for arm64, its main one for
// amd64.
func TestArchiveURL(t *testing.T) {
	if ArchiveURL("arm64") != "http://ports.ubuntu.com/ubuntu-ports" || ArchiveURL("amd64") != "http://archive.ubuntu.com/ubuntu" {
		t.Errorf("%s, %s", ArchiveURL("arm64"), ArchiveURL("amd64"))
	}
}
