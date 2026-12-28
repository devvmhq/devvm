package lima

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/exectest"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/safefile"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/ubuntu"
)

// devvm's share of Lima's download cache: Ubuntu's cloud images from
// devvm's address that a record of devvm's names, as a build that had
// Lima download them left them, and that devvm has its own copy of,
// unchanged for an hour. Never one no record names, which may be your own
// Lima's, one Lima's own templates name, any when Lima's templates can't
// be found, another download (yours), one being written, or an entry
// whose url doesn't hash to its name.
func TestDevvmCache(t *testing.T) {
	home := t.TempDir()
	d := paths.Dirs{Data: filepath.Join(home, "data"), Lima: filepath.Join(home, "lima"), UserCache: filepath.Join(home, ".cache")}
	templates := filepath.Join(home, "templates")
	l := withRoles(&Lima{Dirs: d, Getenv: func(string) string { return "" }, Templates: func() string { return templates }})
	dir, err := l.downloadCache()
	if err != nil || dir != filepath.Join(home, ".cache", "lima", "download", "by-url-sha256") {
		t.Fatal(dir, err)
	}
	cloud := func(date string) string {
		return ubuntu.DefaultURL + "/release-" + date + "/ubuntu-" + ubuntu.Version + "-server-cloudimg-arm64.img"
	}
	old := time.Now().Add(-2 * time.Hour)
	entry := func(url, name string, recent bool) string {
		if name == "" {
			sum := sha256.Sum256([]byte(url))
			name = hex.EncodeToString(sum[:])
		}
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
		for f, data := range map[string]string{"url": url, "data": "x"} {
			if err := os.WriteFile(filepath.Join(p, f), []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if !recent {
			if err := os.Chtimes(p, old, old); err != nil {
				t.Fatal(err)
			}
		}
		return p
	}
	entry(cloud("20260101"), "", false) // no record names it: perhaps your own Lima's
	recorded := entry(cloud("20260201"), "", false)
	templated := entry(cloud("20260501"), "", false)                  // Lima's own templates name it
	entry(cloud("20260301"), "", true)                                // a build downloading it
	entry("https://example.com/yours.img", "", false)                 // your own download
	entry(cloud("20260401"), "0123456789abcdef", false)               // not Lima's layout
	entry(ubuntu.DefaultURL+"/release-20260101/other.img", "", false) // not a cloud image of devvm's
	sums := map[string]string{"20260201": strings.Repeat("0", 64), "20260501": strings.Repeat("5", 64)}
	for date, sum := range sums {
		if err := state.WriteImage(d, "01234567"+date[4:], state.Image{Name: "base", Digest: cloud(date) + " sha256:" + sum}); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(templates, "_images"), 0o700); err != nil {
		t.Fatal(err)
	}
	yaml := "images:\n- location: \"" + cloud("20260501") + "\"\n  arch: \"aarch64\"\n"
	if err := os.WriteFile(filepath.Join(templates, "_images", "ubuntu.yaml"), []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	listed := func() []string {
		t.Helper()
		got, err := l.DevvmCache(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		var ps []string
		for _, e := range got {
			ps = append(ps, e.Path)
		}
		return ps
	}
	// devvm has no copy of its own yet: builds need every entry.
	if got := listed(); len(got) != 0 {
		t.Fatalf("DevvmCache without devvm's own copies = %v, want none", got)
	}
	// Once devvm has its own copy of a recorded image, as it takes one
	// from Lima's cache, Lima's entry is no build's: it goes, unless
	// Lima's templates name it.
	if err := os.MkdirAll(d.UbuntuImages(), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, sum := range sums {
		if err := os.WriteFile(d.UbuntuImage(sum), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if got := listed(); !slices.Equal(got, []string{recorded}) {
		t.Fatalf("DevvmCache with devvm's own copies = %v, want only %s", got, recorded)
	}
	// DeleteCache checks each entry again: the templated one stays.
	if err := l.DeleteCache(t.Context(), []backend.CacheEntry{{Path: recorded}, {Path: templated}}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(recorded); !os.IsNotExist(err) {
		t.Errorf("the recorded entry stayed: %v", err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 6 {
		t.Errorf("left %d entries, want 6", len(entries))
	}
	// Without Lima's templates, devvm can't tell which entries they name,
	// so it frees none, and its run log says why, naming the folder.
	entry(cloud("20260201"), "", false)
	none := filepath.Join(home, "none")
	l.Templates = func() string { return none }
	var log bytes.Buffer
	l.Reporter = &msg.Fake{Log: &log}
	if got := listed(); len(got) != 0 {
		t.Errorf("DevvmCache without Lima's templates = %v, want none", got)
	}
	if !strings.Contains(log.String(), none) || !strings.Contains(log.String(), "no such file") {
		t.Errorf("the run log says %q, want why Lima's templates weren't read", log.String())
	}
}

// Lima's templates are beside the limactl on PATH, as Lima finds them,
// through a link to its binary such as Homebrew's; none without limactl.
func TestLimaTemplates(t *testing.T) {
	prefix := t.TempDir()
	bin, links := filepath.Join(prefix, "Cellar", "lima", "bin"), filepath.Join(prefix, "bin")
	for _, d := range []string{bin, links} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := exectest.WriteFile(filepath.Join(bin, "limactl"), []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(bin, "limactl"), filepath.Join(links, "limactl")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", links)
	resolved, err := filepath.EvalSymlinks(filepath.Join(prefix, "Cellar", "lima"))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := limaTemplates(), filepath.Join(resolved, "share", "lima", "templates"); got != want {
		t.Errorf("limaTemplates = %s, want %s", got, want)
	}
	t.Setenv("PATH", t.TempDir())
	if got := limaTemplates(); got != "" {
		t.Errorf("limaTemplates without limactl = %s, want none", got)
	}
}

// devvm's own copies of the cloud images go on the same rule: one no
// record names and that isn't pinned now, unchanged for an hour, its
// stopped download included. Never the pinned one, a recorded one, a
// recent one or a file that isn't named for a SHA-256.
func TestDevvmCacheOwnImages(t *testing.T) {
	home := t.TempDir()
	d := paths.Dirs{Data: filepath.Join(home, "data"), Lima: filepath.Join(home, "lima"), UserCache: filepath.Join(home, ".cache")}
	l := withRoles(&Lima{Dirs: d, Arch: "arm64", Getenv: func(string) string { return "" }})
	if err := os.MkdirAll(d.UbuntuImages(), 0o700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour)
	file := func(name string, recent bool) string {
		p := filepath.Join(d.UbuntuImages(), name)
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if !recent {
			if err := os.Chtimes(p, old, old); err != nil {
				t.Fatal(err)
			}
		}
		return p
	}
	sum := func(c string) string { return strings.Repeat(c, 64) }
	stale, stopped := file(sum("a")+".img", false), file(sum("b")+".img.part", false)
	imported := file(sum("f")+".img.import", false) // a killed import's
	pinned, recorded := file(sum("c")+".img", false), file(sum("d")+".img", false)
	// A killed import of the pinned image, which devvm has since
	// downloaded whole: no build goes on from it.
	pinnedImport := file(sum("c")+".img.import", false)
	file(sum("e")+".img", true)
	file("notes.txt", false)
	if err := state.WriteUbuntuPin(d, state.UbuntuPin{Release: "release-20260101", File: ubuntu.File("arm64"), Digest: "sha256:" + sum("c"), Pinned: old}); err != nil {
		t.Fatal(err)
	}
	if err := state.WriteImage(d, "0123456789ab", state.Image{Name: "base", Digest: ubuntu.DefaultURL + "/release-20251201/x.img sha256:" + sum("d")}); err != nil {
		t.Fatal(err)
	}
	got, err := l.DevvmCache(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var ps []string
	for _, e := range got {
		ps = append(ps, e.Path)
	}
	if want := []string{stale, stopped, pinnedImport, imported}; !slices.Equal(ps, want) {
		t.Fatalf("DevvmCache = %v, want %v", ps, want)
	}
	if err := l.DeleteCache(t.Context(), append(got, backend.CacheEntry{Path: pinned}, backend.CacheEntry{Path: recorded})); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]bool{stale: false, stopped: false, imported: false, pinnedImport: false, pinned: true, recorded: true} {
		if _, err := os.Stat(p); (err == nil) != want {
			t.Errorf("%s there: %v, want %v", p, err == nil, want)
		}
	}
	// A pin that can't be read frees nothing of devvm's own: its image
	// may be the one the pin names.
	if err := os.WriteFile(d.UbuntuPin(), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	file(sum("a")+".img", false)
	if got, err := l.DevvmCache(t.Context()); err == nil {
		t.Errorf("DevvmCache with an unreadable pin = %v, want its error", got)
	}
	if err := l.DeleteCache(t.Context(), []backend.CacheEntry{{Path: stale}}); err == nil || !regular(stale) {
		t.Errorf("DeleteCache with an unreadable pin: %v, want its error and the image kept", err)
	}
}

// What a VM whose project folder is or holds Lima's download cache can
// leave there, a FIFO at an entry's url or at its image, is no entry of
// devvm's and isn't copied, at once.
func TestLimaCacheFIFO(t *testing.T) {
	entry := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(entry, "url"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(entry, old, old); err != nil {
		t.Fatal(err)
	}
	if _, ok := (limaCache{}).devvmEntry(entry, recorded{}, map[string]bool{}); ok {
		t.Error("an entry whose url is a FIFO is devvm's")
	}
	src := filepath.Join(t.TempDir(), "data")
	if err := syscall.Mkfifo(src, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := copyHashed(t.Context(), src, filepath.Join(t.TempDir(), "image"), 1<<20); !errors.Is(err, safefile.ErrNotRegular) {
		t.Errorf("copyHashed from a FIFO: %v", err)
	}
}
