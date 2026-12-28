package build

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devvmhq/devvm/assets"
	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/pinned"
	"github.com/devvmhq/devvm/internal/skiptest"
	"github.com/devvmhq/devvm/internal/state"
)

// pinOf is the SHA-256 of data, as a script pins it.
func pinOf(data string) string { h := sha256.Sum256([]byte(data)); return hex.EncodeToString(h[:]) }

// namesIn are the names of the files in dir, none when it isn't there.
func namesIn(t *testing.T, dir string) []string {
	t.Helper()
	es, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	var out []string
	for _, e := range es {
		out = append(out, e.Name())
	}
	return out
}

// A layer's build gives back what it fetched of the files its script pins,
// which its record names, and a build with a new key gets them from
// devvm's cache: those its own script pins, and nothing base's build or
// another's gave. What's cached changes no key.
func TestBuildPinnedDownloads(t *testing.T) {
	b, f := testEnv(t)
	x, y := pinOf("x"), pinOf("y")
	foo := filepath.Join(b.Dirs.Layers(), "foo.sh")
	write(t, foo, "#!/bin/bash\nfoo_sha256="+x+"\n")
	shares := map[string][]string{} // by image, what its build's share holds
	f.BuildErr = func(s backend.ImageSpec) error {
		if s.Downloads != nil && s.Downloads.Dir != "" {
			shares[s.Image] = namesIn(t, s.Downloads.Dir)
		}
		return nil
	}
	f.DownloadsOut = tarOf(t, tarEntry{name: "used", data: x + "\n" + y + "\n"}, tarEntry{name: "out/" + x, data: "x"}, tarEntry{name: "out/" + y, data: "y"})
	if err := (Builds{b}).Build(t.Context(), "foo"); err != nil {
		t.Fatal(err)
	}
	was, err := b.Key("foo")
	if err != nil {
		t.Fatal(err)
	}
	if got := namesIn(t, paths.PinnedDownloads(b.Dirs)); !slices.Equal(got, []string{x}) || len(shares) != 0 {
		t.Errorf("the cache holds %q, the builds had %q", got, shares)
	}
	if rec := record(t, b, was); !slices.Equal(rec.Downloads, []string{x}) {
		t.Errorf("foo's record names %q", rec.Downloads)
	}
	base, err := b.Key(image.Base)
	if err != nil {
		t.Fatal(err)
	}
	if rec := record(t, b, base); rec.Downloads != nil {
		t.Errorf("base's record names %q", rec.Downloads)
	}

	write(t, foo, "#!/bin/bash\n# edited\nfoo_sha256="+x+"\n")
	key, err := b.Key("foo")
	if err != nil {
		t.Fatal(err)
	}
	f.DownloadsOut = tarOf(t, tarEntry{name: "used", data: x + "\n"})
	if err := (Builds{b}).Build(t.Context(), "foo"); err != nil {
		t.Fatal(err)
	}
	if !maps.EqualFunc(shares, map[string][]string{"foo": {x}}, slices.Equal[[]string]) {
		t.Errorf("the builds had %q", shares)
	}
	if rec := record(t, b, key); key == was || !slices.Equal(rec.Downloads, []string{x}) {
		t.Errorf("foo's record names %q", rec.Downloads)
	}
	// Its share went with the build, and the key is the same without the
	// cache.
	if got := namesIn(t, paths.PinnedDownloads(b.Dirs)); !slices.Equal(got, []string{x}) {
		t.Errorf("the cache holds %q", got)
	}
	if err := os.RemoveAll(paths.PinnedDownloads(b.Dirs)); err != nil {
		t.Fatal(err)
	}
	if again, err := b.Key("foo"); err != nil || again != key {
		t.Errorf("without the cache, foo's key is %s, not %s: %v", again, key, err)
	}
}

// A build whose recipe pins a repository that devvm's own scripts name
// (pinned.RepoOf) has devvm make its bundle on this machine first, when
// GitRepos says so, and goes on when there's none to be had, from a server
// that doesn't answer; a layer of yours that names one gets none made,
// and without GitRepos no build does.
func TestBuildOwnRepos(t *testing.T) {
	const pin = "94c2977eda06f230aafa9628fcd869123f01896b"
	lines := "omb_repo=https://127.0.0.1:9/omb\nomb_commit=" + pin + "\n"
	for _, tc := range []struct {
		name     string
		gitRepos bool
		feature  bool // omb.sh, devvm's own, names it, or else a layer
		tried    bool
	}{
		{"devvm's script", true, true, true},
		{"without GitRepos", false, true, false},
		{"a layer of yours", true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, _ := testEnv(t)
			b.GitRepos = tc.gitRepos
			var log strings.Builder
			fake(b).Log = &log
			target := image.Name("foo")
			if tc.feature {
				write(t, filepath.Join(assetsDir(b), "features", "omb.sh"), "#!/bin/bash\n"+lines)
				write(t, b.Dirs.Settings(), `{"features": ["omb"]}`)
				target = image.Base
			} else {
				write(t, filepath.Join(b.Dirs.Layers(), "foo.sh"), "#!/bin/bash\n"+lines)
			}
			if err := (Builds{b}).Build(t.Context(), target); err != nil {
				t.Fatal(err)
			}
			if tried := strings.Contains(log.String(), "so the build clones it"); tried != tc.tried {
				t.Errorf("made a bundle: %v, want %v\nthe run log: %s", tried, tc.tried, log.String())
			}
			if got := namesIn(t, paths.PinnedDownloads(b.Dirs)); len(got) != 0 {
				t.Errorf("the cache holds %q", got)
			}
		})
	}
}

// devvm's own scripts name oh-my-bash's repository, at the commit omb.sh
// pins.
func TestOwnRepos(t *testing.T) {
	got := ownRepos(&Env{Assets: assets.FS})
	data, err := fs.ReadFile(assets.FS, "features/omb.sh")
	if err != nil {
		t.Fatal(err)
	}
	n := pinned.Names{}
	n.Add(data)
	if len(got) != 1 || got[0].URL != "https://github.com/ohmybash/oh-my-bash" || !n[got[0].Name()] {
		t.Errorf("got %+v", got)
	}
}

// A build that fails leaves no share, and the cache as it was.
func TestBuildPinnedFails(t *testing.T) {
	b, f := testEnv(t)
	x := pinOf("x")
	write(t, filepath.Join(b.Dirs.Layers(), "foo.sh"), "#!/bin/bash\nfoo_sha256="+x+"\n")
	write(t, paths.PinnedDownload(b.Dirs, x), "x")
	f.BuildErr = func(s backend.ImageSpec) error {
		if s.Image == "foo" {
			return errors.New("the script failed")
		}
		return nil
	}
	if err := (Builds{b}).Build(t.Context(), "foo"); err == nil {
		t.Fatal("no error")
	}
	if got := namesIn(t, paths.PinnedDownloads(b.Dirs)); !slices.Equal(got, []string{x}) {
		t.Errorf("the cache holds %q", got)
	}
}

// With NoShares, as devvm-basebuild builds, no build gets anything cached,
// gives anything back or makes a folder for it, though its files are there.
func TestBuildNoShares(t *testing.T) {
	b, f := testEnv(t)
	x := pinOf("x")
	write(t, filepath.Join(b.Dirs.Layers(), "foo.sh"), "#!/bin/bash\nfoo_sha256="+x+"\n")
	write(t, paths.PinnedDownload(b.Dirs, x), "x")
	b.NoShares = true
	f.BuildErr = func(s backend.ImageSpec) error {
		if s.Downloads != nil {
			t.Errorf("%s's build has downloads: %+v", s.Image, s.Downloads)
		}
		if got := namesIn(t, paths.PinnedDownloads(b.Dirs)); !slices.Equal(got, []string{x}) {
			t.Errorf("during %s's build the cache's folder holds %q", s.Image, got)
		}
		return nil
	}
	if err := (Builds{b}).Build(t.Context(), "foo"); err != nil {
		t.Fatal(err)
	}
	if key, err := b.Key("foo"); err != nil || record(t, b, key).Downloads != nil {
		t.Errorf("foo's record names downloads: %v", err)
	}
}

// pinsOf reads a --from base's conversion and its steps' arguments too.
func TestPinsOf(t *testing.T) {
	got := pinsOf(image.Recipe{
		Origin: []image.Step{{Name: "oci/build.sh", Data: []byte("crane_sha256=" + pinOf("crane"))}},
		Steps:  []image.Step{{Name: "a.sh", Data: []byte("x"), Args: []string{"sum", pinOf("arg")}}, {Name: "b.sh", Data: []byte("b=" + pinOf("b"))}},
	})
	if want := (pinned.Names{pinOf("crane"): true, pinOf("arg"): true, pinOf("b"): true}); !maps.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// gc keeps the files that devvm's own scripts, your layers' and the shared
// tools' lock pin now, and those an image it keeps was built with.
func TestStalePinned(t *testing.T) {
	b, _ := testEnv(t)
	write(t, filepath.Join(assetsDir(b), "features", "x.sh"), "x_sha256="+pinOf("own")+"\n")
	write(t, filepath.Join(b.Dirs.Layers(), "foo.sh"), "foo_sha256="+pinOf("layer")+"\n")
	write(t, filepath.Join(b.Dirs.Layers(), "notes.txt"), pinOf("notes")+"\n")
	if err := os.Mkdir(filepath.Join(b.Dirs.Layers(), "old.sh"), 0o700); err != nil {
		t.Fatal(err)
	}
	write(t, b.Dirs.ToolLock(), `checksum = "sha256:`+pinOf("lock")+`"`+"\n")
	if err := state.WriteImage(b.Dirs, "0123456789ab", state.Image{Name: "foo", Downloads: []string{pinOf("image")}}); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"own", "layer", "notes", "lock", "image", "stale"} {
		p := paths.PinnedDownload(b.Dirs, pinOf(n))
		write(t, p, n)
		at := time.Now().Add(-pinned.Age)
		if err := os.Chtimes(p, at, at); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		gone pinned.Gone
		want []string
	}{
		{pinned.Gone{}, []string{"notes", "stale"}},
		{pinned.Gone{Images: map[string]bool{"0123456789ab": true}}, []string{"image", "notes", "stale"}},
	} {
		s, err := Images{b}.StalePinned(c.gone, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		var got, want []string
		for _, p := range s.Paths {
			got = append(got, filepath.Base(p))
		}
		for _, n := range c.want {
			want = append(want, pinOf(n))
		}
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("%+v: stale %q, want %q", c.gone, got, want)
		}
	}
}

// While a layer can't be read, what it pins isn't known: gc keeps the whole
// cache, and doesn't fail.
func TestStalePinnedUnreadable(t *testing.T) {
	if os.Geteuid() == 0 {
		skiptest.Skip(t, skiptest.Root(), "it needs a file it can't read, and root reads any")
	}
	b, _ := testEnv(t)
	foo, p := filepath.Join(b.Dirs.Layers(), "foo.sh"), paths.PinnedDownload(b.Dirs, pinOf("stale"))
	write(t, foo, "foo_sha256="+pinOf("layer")+"\n")
	write(t, p, "stale")
	at := time.Now().Add(-pinned.Age)
	if err := os.Chtimes(p, at, at); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		path      string
		mode, was os.FileMode
	}{
		{foo, 0, 0o600},
		{b.Dirs.Layers(), 0, 0o700},     // the folder can't be listed
		{b.Dirs.Layers(), 0o400, 0o700}, // nor what's in it looked at
	} {
		if err := os.Chmod(c.path, c.mode); err != nil {
			t.Fatal(err)
		}
		s, err := Images{b}.StalePinned(pinned.Gone{}, time.Now())
		if rerr := os.Chmod(c.path, c.was); rerr != nil {
			t.Fatal(rerr)
		}
		if err != nil || s.Any() {
			t.Errorf("%s at %o: found %q, %v", c.path, c.mode, s.Paths, err)
		}
	}
	if s, err := (Images{b}).StalePinned(pinned.Gone{}, time.Now()); err != nil || len(s.Paths) != 1 {
		t.Errorf("readable: found %q, %v", s.Paths, err)
	}
}
