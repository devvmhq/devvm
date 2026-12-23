// Package pinned is devvm's cache of the files that builds of images and
// shared tools download by a pinned checksum (paths.PinnedDownloads), each
// kept under the checksum that pins it, so a build with a new key needs
// nobody's server for a file that an earlier one fetched.
//
// A build gets the files its own recipe pins, and no others, in a folder
// of its own that its VM mounts read-only (Cache.Open), and gives back
// what it fetched, which devvm checks again before it keeps it
// (Build.take): root in a build VM can write anything, but a file is kept
// only under the checksum its bytes have, and only when the recipe pins
// that checksum. devvm-fetch checks each file once more when a build uses
// it. So neither a changed file here nor another build can change what a
// build makes.
package pinned

import (
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/platform"
)

// Names is a set of the cache's files, by name: a SHA-256 or a SHA-512 in
// lower-case hex, or COMMIT.bundle, the git bundle of a pinned commit and
// its history.
type Names map[string]bool

const bundleExt = ".bundle"

var (
	// word is what a pin is one of in a text: a whole run of letters and
	// digits.
	word = regexp.MustCompile(`[0-9A-Za-z]+`)
	// pinWord is a word that's a pin: a git commit's ID, a SHA-256 or a
	// SHA-512.
	pinWord = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64}|[0-9a-f]{128})$`)
	// fileName is a name of the cache's.
	fileName = regexp.MustCompile(`^(?:[0-9a-f]{40}\.bundle|[0-9a-f]{64}|[0-9a-f]{128})$`)
)

// Add adds the files that text pins: a script's own pins, or a lock's,
// whatever form they're written in, as each is a word of its own.
func (n Names) Add(text []byte) {
	for _, w := range word.FindAll(text, -1) {
		switch {
		case !pinWord.Match(w):
		case len(w) == 2*20:
			n[string(w)+bundleExt] = true
		default:
			n[string(w)] = true
		}
	}
}

// Cache is the cache as a build uses it.
type Cache struct {
	Dirs paths.Dirs
	// Reporter has the run log, where what's left out is named, and the
	// run's cleanups.
	msg.Reporter
	// Spare is the most that may be written to a folder and leave the host
	// the room it needs (backend.Space's Spare); nil for no limit.
	Spare func(dir string) (uint64, error)
}

// NewCache is d's cache for builds on h, which leave h's disk the room
// that space says it needs.
func NewCache(d paths.Dirs, r msg.Reporter, space backend.Space, h backend.Host) Cache {
	return Cache{Dirs: d, Reporter: r, Spare: func(dir string) (uint64, error) { return space.Spare(h, dir) }}
}

// Build is one build's use of the cache.
type Build struct {
	c      Cache
	pins   Names
	dir    string // its share on the host; "" for none
	used   Names  // what it said it used, of its pins
	remove func() // takes its cleanup off the run's
	unlock func() // lets go of its share's lock; nil for none held
}

// The folders of the cache's own beside its files: each build's share, and
// each file while it's written.
const (
	sharePrefix = ".share-"
	takenPrefix = ".taken-"
)

// Open readies the cache for a build that pins pins: the cached files among
// them, each checked again, are linked into a folder of the build's own,
// which it mounts read-only. It returns nil for a build that pins nothing.
// A file that can't be linked, or isn't what its name says, is left out,
// named in the run log, and the build downloads it. The caller closes it
// once the build has ended.
func (c Cache) Open(ctx context.Context, pins Names) (*Build, error) {
	if len(pins) == 0 {
		return nil, nil //nolint:nilnil // no build to close, and its methods take nil
	}
	b := &Build{c: c, pins: pins, used: Names{}}
	var cached []string
	for _, name := range slices.Sorted(maps.Keys(pins)) {
		if fi, err := os.Lstat(paths.PinnedDownload(c.Dirs, name)); err == nil && fi.Mode().IsRegular() {
			cached = append(cached, name)
		}
	}
	if len(cached) == 0 {
		b.remove = func() {}
		return b, nil
	}
	dir, err := shareDir(paths.PinnedDownloads(c.Dirs))
	if err != nil {
		c.logf("this build can't use devvm's cache of downloads: %v", err)
		b.remove = func() {}
		return b, nil
	}
	b.dir = dir
	b.remove = c.AddCleanup(func(context.Context) { _ = os.RemoveAll(dir) })
	// Held until the build ends, however it does, so gc knows a share in use
	// from one that a killed build left, whatever its age.
	unlock, ok, err := platform.TryLockDir(dir)
	if ok {
		b.unlock = unlock
	} else {
		c.logf("this build's share of devvm's cache of downloads has no lock: %v", err)
	}
	linked := 0
	for _, name := range cached {
		err := b.link(ctx, name)
		if ctx.Err() != nil {
			b.Close()
			return nil, ctx.Err()
		}
		if err != nil {
			c.logf("%s in devvm's cache of downloads isn't used: %v", name, err)
			continue
		}
		linked++
	}
	if linked == 0 {
		// A build mounts no empty share.
		b.Close()
		b.dir, b.remove = "", func() {}
	}
	return b, nil
}

// shareDir makes a build's share in root, by its real path, which is what
// Lima mounts. root is the user's alone.
func shareDir(root string) (string, error) {
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	return os.MkdirTemp(root, sharePrefix)
}

// link puts the cached file named name in the build's share, checked.
func (b *Build) link(ctx context.Context, name string) error {
	src, dst := paths.PinnedDownload(b.c.Dirs, name), filepath.Join(b.dir, name)
	// Used now, so gc leaves it while this build may yet record it.
	now := time.Now()
	_ = os.Chtimes(src, now, now)
	err := linkOrCopy(ctx, src, dst)
	if err == nil {
		err = check(ctx, dst, name)
	}
	if err != nil {
		_ = os.Remove(dst)
	}
	return err
}

// Downloads is what the build's backend is given; nil for a nil b.
func (b *Build) Downloads() *backend.Downloads {
	if b == nil {
		return nil
	}
	return &backend.Downloads{Dir: b.dir, Take: b.take}
}

// Used is the build's download set, for its record: the files it used of
// those its recipe pins, sorted. nil for a nil b.
func (b *Build) Used() []string {
	if b == nil {
		return nil
	}
	return slices.Sorted(maps.Keys(b.used))
}

// Close deletes the build's share. The files it links stay cached.
func (b *Build) Close() {
	if b == nil {
		return
	}
	if b.dir != "" {
		_ = os.RemoveAll(b.dir)
	}
	if b.unlock != nil {
		b.unlock()
		b.unlock = nil
	}
	b.remove()
}

// logf writes a line to the run log.
func (c Cache) logf(format string, args ...any) {
	_, _ = io.WriteString(c.LogWriter(), "devvm: "+fmt.Sprintf(format, args...)+"\n")
}

// linkOrCopy gives dst src's bytes: a hard link to it, or a copy where that
// fails, as on a disk with no hard links. It fails too, as if src weren't
// there, while another build's take puts the same file in its place, as
// Linux links no file whose last name has just gone, but opens it.
func linkOrCopy(ctx context.Context, src, dst string) error {
	if os.Link(src, dst) == nil {
		return nil
	}
	in, err := os.Open(src) //nolint:gosec // a file of the cache's, by a checked name
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o400) //nolint:gosec // in the build's own folder
	if err != nil {
		return err
	}
	_, err = io.Copy(out, ctxReader{ctx, in})
	return errors.Join(err, out.Close())
}

// check returns an error unless the file at path is what name says: its
// bytes' checksum, or the bundle of its commit.
func check(ctx context.Context, path, name string) error {
	f, err := os.Open(path) //nolint:gosec // a file of the cache's, by a checked name
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if commit, ok := strings.CutSuffix(name, bundleExt); ok {
		return checkBundle(f, commit)
	}
	h := hashOf(name)
	if _, err := io.Copy(h, ctxReader{ctx, f}); err != nil {
		return err
	}
	if hex.EncodeToString(h.Sum(nil)) != name {
		return errors.New("its bytes have another checksum")
	}
	return nil
}

// hashOf is the hash that name, a checksum, is of.
func hashOf(name string) hash.Hash {
	if len(name) == 2*sha512.Size {
		return sha512.New()
	}
	return sha256.New()
}

// checkBundle returns an error unless r starts as a git bundle of commit
// does (gitformat-bundle(5)), as omb.sh makes one: version 2, whole, with
// no prerequisite, and one reference, refs/heads/pinned, at commit, before
// its pack. git checks the rest wherever it's cloned, as it works out each
// object's ID from its bytes, down from the commit's.
func checkBundle(r io.Reader, commit string) error {
	want := "# v2 git bundle\n" + commit + " refs/heads/pinned\n\nPACK"
	got := make([]byte, len(want))
	if _, err := io.ReadFull(r, got); err != nil || string(got) != want {
		return errors.New("it isn't a git bundle of the pinned commit alone")
	}
	return nil
}

// ctxReader reads r until ctx ends, then fails with its error.
type ctxReader struct {
	ctx context.Context //nolint:containedctx // for one copy
	r   io.Reader
}

func (c ctxReader) Read(b []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(b)
}
