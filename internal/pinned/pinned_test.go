package pinned

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/exectest"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/state"
)

func sum256(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }
func sum512(s string) string { h := sha512.Sum512([]byte(s)); return hex.EncodeToString(h[:]) }

const (
	commit = "94c2977eda06f230aafa9628fcd869123f01896b"
	other  = "0000000000000000000000000000000000000001"
)

// bundleOf is a git bundle as omb.sh makes one, of commit c.
func bundleOf(c string) string {
	return "# v2 git bundle\n" + c + " refs/heads/pinned\n\nPACK\x00\x00\x00\x02rest"
}

// testing cache: its folder, its run log and its cleanups.
type cache struct {
	Cache
	t        *testing.T
	log      strings.Builder
	cleanups []func(context.Context)
}

func newCache(t *testing.T) *cache {
	t.Helper()
	c := &cache{t: t}
	c.Dirs = paths.Dirs{Data: filepath.Join(t.TempDir(), "data")}
	c.Reporter = &msg.Fake{Log: &c.log, OnCleanup: func(f func(context.Context)) func() {
		c.cleanups = append(c.cleanups, f)
		i := len(c.cleanups) - 1
		return func() { c.cleanups[i] = nil }
	}}
	return c
}

// has puts data in the cache as name.
func (c *cache) has(name, data string) {
	c.t.Helper()
	if err := state.PrivateDir(paths.PinnedDownloads(c.Dirs)); err != nil {
		c.t.Fatal(err)
	}
	if err := os.WriteFile(paths.PinnedDownload(c.Dirs, name), []byte(data), 0o400); err != nil {
		c.t.Fatal(err)
	}
}

// files are the cache's, by name, with what each holds.
func (c *cache) files() map[string]string { return filesOf(c.t, paths.PinnedDownloads(c.Dirs)) }

func filesOf(t *testing.T, dir string) map[string]string {
	t.Helper()
	got := map[string]string{}
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.IsDir() {
			got[e.Name()+"/"] = ""
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name())) //nolint:gosec // the test's own folder
		if err != nil {
			t.Fatal(err)
		}
		got[e.Name()] = string(b)
	}
	return got
}

func (c *cache) open(pins ...string) *Build {
	c.t.Helper()
	n := Names{}
	for _, p := range pins {
		n[p] = true
	}
	b, err := c.Open(c.t.Context(), n)
	if err != nil {
		c.t.Fatal(err)
	}
	return b
}

func wantFiles(t *testing.T, what string, got map[string]string, want map[string]string) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("%s: %q, want %q", what, got, want)
		return
	}
	for n, w := range want {
		if g, ok := got[n]; !ok || g != w {
			t.Errorf("%s: %s = %q (%v), want %q", what, n, g, ok, w)
		}
	}
}

// entry is one of a stream's.
type entry struct {
	name, data string
	kind       byte
	link       string
}

func stream(t *testing.T, es ...entry) []byte {
	t.Helper()
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	for _, e := range es {
		h := &tar.Header{Name: e.name, Mode: 0o644, Size: int64(len(e.data)), Typeflag: tar.TypeReg, Linkname: e.link}
		if e.kind != 0 {
			h.Typeflag, h.Size = e.kind, 0
		}
		if err := w.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Size > 0 {
			if _, err := io.WriteString(w, e.data); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// A text's pins are its whole words of a commit's, a SHA-256's or a
// SHA-512's length, in lower-case hex, however they're written.
func TestNames(t *testing.T) {
	a, b := sum256("a"), sum512("b")
	n := Names{}
	n.Add([]byte("x_sha256_arm64=" + a + "\nomb_commit=" + commit + "\n"))
	n.Add([]byte(`checksum = "sha512:` + b + `"`))
	n.Add([]byte("upper=" + strings.ToUpper(sum256("c")) + " long=" + a + "0 joined=z" + sum256("d") + " short=" + a[:63]))
	want := []string{commit + ".bundle", a, b}
	slices.Sort(want)
	var got []string
	for name := range n {
		got = append(got, name)
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

// A build's share has the cached files its recipe pins and no others, by
// links to them, and goes once the build is closed, the cache as it was.
func TestOpen(t *testing.T) {
	c := newCache(t)
	a, b, big := sum256("a"), sum256("b"), sum512("big")
	c.has(a, "a")
	c.has(b, "b")
	c.has(big, "big")
	c.has(commit+".bundle", bundleOf(commit))
	was := c.files()
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(paths.PinnedDownload(c.Dirs, a), old, old); err != nil {
		t.Fatal(err)
	}
	bd := c.open(a, big, commit+".bundle", sum256("not cached"))
	d := bd.Downloads()
	wantFiles(t, "the share", filesOf(t, d.Dir), map[string]string{a: "a", big: "big", commit + ".bundle": bundleOf(commit)})
	if fi, err := os.Stat(paths.PinnedDownload(c.Dirs, a)); err != nil || time.Since(fi.ModTime()) > time.Hour {
		t.Errorf("a file in use isn't marked as used: %v", err)
	}
	if dir, err := filepath.EvalSymlinks(d.Dir); err != nil || dir != d.Dir {
		t.Errorf("the share isn't at its real path: %q, %v", d.Dir, err)
	}
	one, err1 := os.Stat(filepath.Join(d.Dir, a))
	two, err2 := os.Stat(paths.PinnedDownload(c.Dirs, a))
	if err1 != nil || err2 != nil || !os.SameFile(one, two) {
		t.Errorf("not a link: %v, %v", err1, err2)
	}
	bd.Close()
	wantFiles(t, "the cache", c.files(), was)
	if c.cleanups[0] != nil {
		t.Error("its cleanup is still the run's")
	}
}

// A run that's interrupted deletes its build's share as it ends.
func TestOpenInterrupted(t *testing.T) {
	c := newCache(t)
	c.has(sum256("a"), "a")
	d := c.open(sum256("a")).Downloads()
	c.cleanups[0](t.Context())
	if _, err := os.Stat(d.Dir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the share is there after the run: %v", err)
	}
}

// A build that pins nothing has no use of the cache, and one whose files
// aren't cached mounts nothing but still gives back.
func TestOpenNone(t *testing.T) {
	c := newCache(t)
	b := c.open()
	if b != nil || b.Downloads() != nil || b.Used() != nil {
		t.Errorf("a build with no pin: %+v", b)
	}
	b.Close()
	b = c.open(sum256("a"))
	if d := b.Downloads(); d == nil || d.Dir != "" || d.Take == nil {
		t.Errorf("a build with nothing cached: %+v", d)
	}
	b.Close()
	wantFiles(t, "the data folder", filesOf(t, c.Dirs.Data), map[string]string{})
}

// A cached file whose bytes changed isn't given to a build, nor one that's
// a link, and the run log names it.
func TestOpenDamaged(t *testing.T) {
	c := newCache(t)
	a, b, l := sum256("a"), sum256("b"), sum256("l")
	c.has(a, "changed")
	c.has(b, "b")
	c.has(commit+".bundle", bundleOf(other))
	target := filepath.Join(t.TempDir(), "host")
	if err := os.WriteFile(target, []byte("l"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, paths.PinnedDownload(c.Dirs, l)); err != nil {
		t.Fatal(err)
	}
	bd := c.open(a, b, l, commit+".bundle")
	wantFiles(t, "the share", filesOf(t, bd.Downloads().Dir), map[string]string{b: "b"})
	bd.Close()
	for _, n := range []string{a, commit + ".bundle"} {
		if !strings.Contains(c.log.String(), n) {
			t.Errorf("the run log doesn't name %s: %s", n, c.log.String())
		}
	}
	// Nothing left to give: no share.
	bd = c.open(a)
	if d := bd.Downloads(); d.Dir != "" {
		t.Errorf("an empty share: %q", d.Dir)
	}
	bd.Close()
	for n := range c.files() {
		if strings.HasPrefix(n, ".") {
			t.Errorf("left %s", n)
		}
	}
}

// An interrupt while the share is made ends the build and leaves none.
func TestOpenCanceled(t *testing.T) {
	c := newCache(t)
	c.has(sum256("a"), "a")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := c.Open(ctx, Names{sum256("a"): true}); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
	wantFiles(t, "the cache", c.files(), map[string]string{sum256("a"): "a"})
}

// What a build fetched is kept, read-only, under the checksum its recipe
// pins, and the build's set is what it used of its pins, from both of the
// VMs that a build can have, a bundle the cache gave it among them.
func TestTake(t *testing.T) {
	c := newCache(t)
	a, b, big, given := sum256("a"), sum256("b"), sum512("big"), sum256("given")
	bd := c.open(a, b, big, given, commit+".bundle")
	if err := bd.Downloads().Take(bytes.NewReader(stream(t,
		entry{name: "used", data: a + "\n" + big + "\n" + given + "\n" + sum256("unpinned") + "\n" + commit + ".bundle\n"},
		entry{name: "out/", kind: tar.TypeDir}, entry{name: "out/" + a, data: "a"}, entry{name: "out/" + big, data: "big"},
	))); err != nil {
		t.Fatal(err)
	}
	if err := bd.Downloads().Take(bytes.NewReader(stream(t,
		entry{name: "used", data: b + "\n"}, entry{name: "out", kind: tar.TypeDir}, entry{name: "out/" + b, data: "b"},
	))); err != nil {
		t.Fatal(err)
	}
	bd.Close()
	wantFiles(t, "the cache", c.files(), map[string]string{a: "a", b: "b", big: "big"})
	fi, err := os.Stat(paths.PinnedDownload(c.Dirs, a))
	if err != nil || fi.Mode().Perm()&0o222 != 0 {
		t.Errorf("a kept file can be written: %v, %v", fi.Mode(), err)
	}
	want := []string{a, b, big, given, commit + ".bundle"}
	slices.Sort(want)
	if got := bd.Used(); !slices.Equal(got, want) {
		t.Errorf("used %q, want %q", got, want)
	}
	if c.log.String() != "" {
		t.Errorf("the run log: %s", c.log.String())
	}
}

// Root in a build VM gives back what it likes, and none of it is kept but
// a pinned file whole: nothing the recipe doesn't pin, nothing with
// other bytes, no bundle at all, however good or bad its pack, no link,
// device or name out of its folder. A file that's cached stays as it is.
func TestTakeHostile(t *testing.T) {
	// No git on this machine parses what a build gives back: one that
	// ran would leave its mark.
	bin := t.TempDir()
	ran := filepath.Join(t.TempDir(), "ran")
	if err := exectest.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\necho \"$@\" >> "+ran+"\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	defer func() {
		if b, err := os.ReadFile(ran); err == nil { //nolint:gosec // the test's own
			t.Errorf("a take ran git: %s", b)
		}
	}()
	a, unpinned, b := sum256("a"), sum256("unpinned"), commit+".bundle"
	used := entry{name: "used", data: strings.Join([]string{a, unpinned, b, other + ".bundle", "../../x", ""}, "\n")}
	for _, tc := range []struct {
		name string
		es   []entry
	}{
		{"other bytes", []entry{used, {name: "out/" + a, data: "evil"}}},
		{"not pinned", []entry{used, {name: "out/" + unpinned, data: "unpinned"}}},
		{"not in used", []entry{{name: "used"}, {name: "out/" + a, data: "a"}}},
		{"used after it", []entry{{name: "out/" + a, data: "a"}, used}},
		{"a commit that isn't pinned", []entry{used, {name: "out/" + other + ".bundle", data: bundleOf(other)}}},
		{"another commit's bundle", []entry{used, {name: "out/" + b, data: bundleOf(other)}}},
		{"a second reference", []entry{used, {name: "out/" + b, data: "# v2 git bundle\n" + commit + " refs/heads/pinned\n" + other + " refs/heads/x\n\nPACK"}}},
		{"a prerequisite", []entry{used, {name: "out/" + b, data: "# v2 git bundle\n-" + other + " x\n" + commit + " refs/heads/pinned\n\nPACK"}}},
		{"a cut bundle", []entry{used, {name: "out/" + b, data: bundleOf(commit)[:30]}}},
		// Whatever its pack holds, a delta bomb or unreachable junk.
		{"a bundle of the pinned commit", []entry{used, {name: "out/" + b, data: bundleOf(commit)}}},
		{"a link", []entry{used, {name: "out/" + a, kind: tar.TypeSymlink, link: "/etc/passwd"}}},
		{"a hard link", []entry{used, {name: "out/" + a, kind: tar.TypeLink, link: "/etc/passwd"}}},
		{"a device", []entry{used, {name: "out/" + a, kind: tar.TypeChar}}},
		{"a path out", []entry{used, {name: "out/../../" + a, data: "a"}, {name: "/" + a, data: "a"}, {name: "out/x/" + a, data: "a"}}},
		{"used as a link", []entry{{name: "used", kind: tar.TypeSymlink, link: "/etc/passwd"}, {name: "out/" + a, data: "a"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCache(t)
			bd := c.open(a, b)
			if err := bd.take(bytes.NewReader(stream(t, tc.es...))); err != nil {
				t.Fatal(err)
			}
			bd.Close()
			wantFiles(t, "the cache", c.files(), map[string]string{})
			if c.log.String() == "" {
				t.Error("nothing in the run log")
			}
			for _, dir := range []string{c.Dirs.Data, filepath.Dir(c.Dirs.Data)} {
				got := filesOf(t, dir)
				delete(got, "downloads/")
				delete(got, filepath.Base(c.Dirs.Data)+"/")
				wantFiles(t, dir, got, map[string]string{})
			}
		})
	}
	t.Run("a cached file", func(t *testing.T) {
		c := newCache(t)
		c.has(a, "a")
		c.has(b, bundleOf(commit))
		bd := c.open(a, b)
		if err := bd.take(bytes.NewReader(stream(t, used, entry{name: "out/" + a, data: "evil"},
			entry{name: "out/" + b, data: bundleOf(commit) + "junk"}))); err != nil {
			t.Fatal(err)
		}
		bd.Close()
		wantFiles(t, "the cache", c.files(), map[string]string{a: "a", b: bundleOf(commit)})
	})
}

// A take stops at its limits, whatever of the stream it would keep, and
// keeps what it had by then; a file over its own is left out, and the
// next is kept.
func TestTakeLimits(t *testing.T) {
	a, b := sum256("a"), sum256(strings.Repeat("b", 2000))
	used := entry{name: "used", data: a + "\n" + b + "\n"}
	fileA, fileB := entry{name: "out/" + a, data: "a"}, entry{name: "out/" + b, data: strings.Repeat("b", 2000)}
	for _, tc := range []struct {
		name string
		most takeLimits
		es   []entry
		fail bool
		want map[string]string
	}{
		{"a file's", takeLimits{1000, 1 << 20, 10}, []entry{used, fileB, fileA}, false, map[string]string{a: "a"}},
		{"all's", takeLimits{4000, 1000, 10}, []entry{used, fileA, fileB}, true, map[string]string{a: "a"}},
		{"all's, by what isn't kept", takeLimits{4000, 3000, 10}, []entry{used, {name: "junk", data: strings.Repeat("j", 2900)}, fileA, fileB}, true, map[string]string{}},
		{"the entries'", takeLimits{4000, 1 << 20, 2}, []entry{used, fileA, fileB}, true, map[string]string{a: "a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCache(t)
			bd := c.open(a, b)
			if err := bd.takeWithin(bytes.NewReader(stream(t, tc.es...)), tc.most); (err != nil) != tc.fail {
				t.Errorf("got %v", err)
			}
			bd.Close()
			wantFiles(t, "the cache", c.files(), tc.want)
		})
	}
	// A list of what it used that never ends, and a stream that isn't a tar
	// or is cut within a file.
	c := newCache(t)
	bd := c.open(a, b)
	if err := bd.take(bytes.NewReader(stream(t, entry{name: "used", data: strings.Repeat("x", maxUsed+1)}))); err == nil {
		t.Error("a list with no end: no error")
	}
	if err := bd.take(strings.NewReader(strings.Repeat("junk", 1000))); err == nil {
		t.Error("not a tar: no error")
	}
	s := stream(t, used, fileB)
	if err := bd.take(bytes.NewReader(s[:len(s)-2500])); err == nil {
		t.Error("a cut stream: no error")
	}
	bd.Close()
	wantFiles(t, "the cache", c.files(), map[string]string{})
}

// A file the disk has no room for is left out, named in the run log, and
// the build goes on.
func TestTakeNoRoom(t *testing.T) {
	c := newCache(t)
	c.Spare = func(string) (uint64, error) { return 10, nil }
	a, b := sum256("a"), sum256(strings.Repeat("b", 11))
	bd := c.open(a, b)
	if err := bd.take(bytes.NewReader(stream(t, entry{name: "used", data: a + "\n" + b + "\n"},
		entry{name: "out/" + b, data: strings.Repeat("b", 11)}, entry{name: "out/" + a, data: "a"}))); err != nil {
		t.Fatal(err)
	}
	bd.Close()
	wantFiles(t, "the cache", c.files(), map[string]string{a: "a"})
	if !strings.Contains(c.log.String(), b) {
		t.Errorf("the run log: %s", c.log.String())
	}
}

// The run log names the first files left out, never as many as a VM sends.
func TestTakeLogBound(t *testing.T) {
	c := newCache(t)
	bd := c.open(sum256("a"))
	var es []entry
	for range 200 {
		es = append(es, entry{name: "out/junk\x1b[2J\nx"})
	}
	if err := bd.take(bytes.NewReader(stream(t, es...))); err != nil {
		t.Fatal(err)
	}
	bd.Close()
	if n := strings.Count(c.log.String(), "\n"); n != maxNamed+1 || strings.Contains(c.log.String(), "\x1b") {
		t.Errorf("%d lines in the run log: %q", n, c.log.String())
	}
}

// Builds side by side that fetched the same file, or use it as another
// gives it back, each end with it whole.
func TestTakeSideBySide(t *testing.T) {
	c := newCache(t)
	data := strings.Repeat("a", 1<<20)
	a := sum256(data)
	c.has(a, data)
	in := stream(t, entry{name: "used", data: a + "\n"}, entry{name: "out/" + a, data: data})
	using := c.open(a)
	done := make(chan error, 8)
	for range 8 {
		b := &Build{c: Cache{Dirs: c.Dirs, Reporter: &msg.Fake{}}, pins: Names{a: true}, used: Names{}}
		go func() { done <- b.take(bytes.NewReader(in)) }()
	}
	for range 8 {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	wantFiles(t, "a share in use", filesOf(t, using.share.Dir), map[string]string{a: data})
	using.Close()
	wantFiles(t, "the cache", c.files(), map[string]string{a: data})
}

// A build gets a cached file though other builds keep putting the same one
// in its place, and one that's gone is an error.
func TestLinkWhileReplaced(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	put := func(i int) error {
		tmp := filepath.Join(dir, "tmp"+strconv.Itoa(i))
		return errors.Join(os.WriteFile(tmp, []byte("a"), 0o600), os.Rename(tmp, src))
	}
	if err := put(0); err != nil {
		t.Fatal(err)
	}
	s, err := OpenShare(&msg.Fake{}, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// Each puts the file a set number of times, not until the links are done:
	// macOS keeps a link waiting for as long as its file is being replaced.
	running := 4
	done := make(chan error, running)
	for i := range running {
		go func() {
			var err error
			for n := 0; n < 2000 && err == nil; n++ {
				err = put(i)
			}
			done <- err
		}()
	}
	for i := 0; running > 0; i++ {
		select {
		case err := <-done:
			running--
			if err != nil {
				t.Error(err)
			}
		default:
		}
		name := "dst" + strconv.Itoa(i)
		if err := s.Link(t.Context(), src, name, sum256("a")); err != nil {
			t.Errorf("try %d: %v", i, err)
			break
		}
		if b, err := os.ReadFile(filepath.Join(s.Dir, name)); err != nil || string(b) != "a" { //nolint:gosec // the test's own folder
			t.Errorf("try %d: %q, %v", i, b, err)
			break
		}
	}
	for range running {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	if err := s.Link(t.Context(), filepath.Join(dir, "none"), "x", sum256("a")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a file that's gone: %v", err)
	}
}

// gc deletes the files that no recipe and no record names, and what a
// killed build left, once a day old, and nothing else.
func TestStale(t *testing.T) {
	c := newCache(t)
	names := map[string]string{}
	for _, n := range []string{"needed", "image", "tool", "gone image", "gone tool", "new", "stale"} {
		names[n] = sum256(n)
		c.has(names[n], n)
	}
	root := paths.PinnedDownloads(c.Dirs)
	for _, d := range []string{".share-old", ".share-new"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{".taken-old", "yours"} {
		if err := os.WriteFile(filepath.Join(root, f), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != names["new"] && e.Name() != ".share-new" {
			at := now.Add(-Age)
			if err := os.Chtimes(filepath.Join(root, e.Name()), at, at); err != nil {
				t.Fatal(err)
			}
		}
	}
	const keptKey, goneKey = "0123456789ab", "0123456789cd"
	const keptTool, goneTool = "go-1.2.3-0123456789ab.erofs", "go-1.2.2-0123456789ab.erofs"
	for key, n := range map[string]string{keptKey: "image", goneKey: "gone image"} {
		if err := state.WriteImage(c.Dirs, key, state.Image{Name: "base", Downloads: []string{names[n]}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(c.Dirs.Tools(), 0o700); err != nil {
		t.Fatal(err)
	}
	for file, n := range map[string]string{keptTool: "tool", goneTool: "gone tool"} {
		if err := state.WriteToolImage(c.Dirs, file, state.ToolImage{SHA256: "aa", Libc: "gnu", Backend: "lima", Downloads: []string{names[n]}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(c.Dirs.Tools(), "bad.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}

	was := c.files()
	s, err := FindStale(c.Dirs, Names{names["needed"]: true}, Gone{Images: map[string]bool{goneKey: true}, Tools: map[string]bool{goneTool: true}}, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Paths) != 5 || s.Size != int64(len("gone image"+"gone tool"+"stale"+"x")) {
		t.Errorf("found %+v", s)
	}
	wantFiles(t, "after looking", c.files(), was)
	if n, _, err := Usage(c.Dirs); err != nil || n != 8 {
		t.Errorf("with a half-written file, Usage counts %d, %v", n, err)
	}

	// The image went; its backend kept the tool image. A build used
	// another file since.
	if err := state.RemoveImage(c.Dirs, goneKey); err != nil {
		t.Fatal(err)
	}
	if n, err := s.Delete(); err != nil || n != 4 {
		t.Errorf("deleted %d, %v", n, err)
	}
	want := was
	for _, n := range []string{names["gone image"], names["stale"], ".share-old/", ".taken-old"} {
		delete(want, n)
	}
	wantFiles(t, "after gc", c.files(), want)
	if n, size, err := Usage(c.Dirs); err != nil || n != 5 || size != int64(len("needed"+"image"+"tool"+"gone tool"+"new")) {
		t.Errorf("Usage = %d, %d, %v", n, size, err)
	}
}

// gc leaves the share of a build that's still running, however long ago it
// began and whatever the clock did since, and finds what a killed one left
// though it's dated ahead. A build that has ended holds no lock.
func TestStaleShareInUse(t *testing.T) {
	c := newCache(t)
	a := sum256("a")
	c.has(a, "a")
	b := c.open(a)
	// The share's path is a real one, and gc's is as Dirs has it.
	dir := filepath.Join(paths.PinnedDownloads(c.Dirs), filepath.Base(b.Downloads().Dir))
	for _, by := range []time.Duration{48 * time.Hour, -48 * time.Hour} {
		if s, err := FindStale(c.Dirs, Names{a: true}, Gone{}, time.Now().Add(by)); err != nil || s.Any() {
			t.Errorf("a running build, the clock %v on: %q, %v", by, s.Paths, err)
		}
	}
	b.share.unlock() // as when it's killed
	b.share.unlock = nil
	for _, by := range []time.Duration{48 * time.Hour, -48 * time.Hour} {
		if s, err := FindStale(c.Dirs, Names{a: true}, Gone{}, time.Now().Add(by)); err != nil || !slices.Equal(s.Paths, []string{dir}) {
			t.Errorf("a killed build, the clock %v on: %q, %v", by, s.Paths, err)
		}
	}
	b.Close()
}

// A file that a build used after gc looked stays.
func TestStaleUsedSince(t *testing.T) {
	c := newCache(t)
	a := sum256("a")
	c.has(a, "a")
	at := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(paths.PinnedDownload(c.Dirs, a), at, at); err != nil {
		t.Fatal(err)
	}
	s, err := FindStale(c.Dirs, Names{}, Gone{}, time.Now())
	if err != nil || len(s.Paths) != 1 {
		t.Fatalf("found %+v, %v", s, err)
	}
	b := c.open(a)
	if n, err := s.Delete(); err != nil || n != 0 {
		t.Errorf("deleted %d, %v", n, err)
	}
	b.Close()
	wantFiles(t, "the cache", c.files(), map[string]string{a: "a"})
	// No cache at all.
	none, err := FindStale(paths.Dirs{Data: t.TempDir()}, Names{}, Gone{}, time.Now())
	if err != nil || none.Any() {
		t.Errorf("no cache: %+v, %v", none, err)
	}
	if n, err := none.Delete(); err != nil || n != 0 {
		t.Errorf("no cache: deleted %d, %v", n, err)
	}
}
