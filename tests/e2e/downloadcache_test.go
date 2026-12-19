//go:build e2e

package e2e

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/devvmhq/devvm/internal/fetch"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/ubuntu"
)

// The download section's cache of devvm-basebuild's base goes stale once
// Ubuntu's archive moves on. The check that builds a base at the cached
// base's snapshot, with the snapshot service at an address nothing
// answers on (atRecord), gets each package from the live archive, whose
// lists name only each pocket's newest versions. The release pocket
// never changes once Ubuntu has released it, but -updates and -security
// replace a version with the next, and the old one leaves their lists.
// So the cache is built again when the live archive's lists of those
// pockets no longer name a package of the cached record that the
// snapshot's lists of them named: apt could get that package only from
// the snapshot service.

// Caps on what the check reads of a record: a line and an entry of a
// package list, an InRelease, a list unpacked, and its packages.json.
const (
	listLineMax  = 1 << 20
	listEntryMax = 4 << 20
	inReleaseMax = 16 << 20
	listMax      = 512 << 20
	recordSetMax = 64 << 20
)

// goneFrom is the first package of set that changing, the SHA-256s of
// the packages the snapshot's lists of -updates and -security name,
// holds and live, the live archive's, doesn't.
func goneFrom(set []state.Package, changing, live map[string]bool) (state.Package, bool) {
	for _, p := range set {
		if changing[p.SHA256] && !live[p.SHA256] {
			return p, true
		}
	}
	return state.Package{}, false
}

// snapshotFetches is each of text's lines for a package apt failed to
// download from the snapshot service at the address atRecord gives it,
// where nothing answers; "" for none.
func snapshotFetches(text string) string {
	re := regexp.MustCompile(`(?m)^.*Failed to fetch http://127\.0\.0\.1:9/\S*/pool/.*$`)
	return strings.Join(re.FindAllString(text, -1), "\n")
}

// failedPool is the packages of set whose download from the snapshot
// service at the address atRecord gives it, where nothing answers, failed
// in text, each once, by its pool file: the path apt asked for after
// pool/, its escapes undone, is the Filename its entry names, which
// leaves out an epoch. ok is false when any download from that address
// failed (E: or W:) for a file that isn't a package of set, such as a
// list, which a build reads from devvm's copies, never the service.
func failedPool(text string, set []state.Package) (failed []state.Package, ok bool) {
	re := regexp.MustCompile(`Failed to fetch http://127\.0\.0\.1:9/(\S*)`)
	for _, m := range re.FindAllStringSubmatch(text, -1) {
		_, file, found := strings.Cut(m[1], "/pool/")
		if !found {
			return nil, false
		}
		if u, err := url.PathUnescape(file); err == nil {
			file = u
		}
		i := slices.IndexFunc(set, func(p state.Package) bool { return HasLine(p.Entry, "Filename: pool/"+file) })
		if i < 0 {
			return nil, false
		}
		if !slices.Contains(failed, set[i]) {
			failed = append(failed, set[i])
		}
	}
	return failed, true
}

// droppedFrom says why a build whose output is text failed for packages
// only the snapshot service gives: some download from the unreachable
// service failed, every one for a package of set, the packages a build
// of the same snapshot recorded (failedPool), and gone, given them, says
// each is one apt can't get from Ubuntu's archive, and cached says none
// is in devvm's own package cache either. "" when none failed, or one
// failed that isn't such a package: then the build failed for another
// reason. One devvm's cache holds is an error: a build could have taken
// it from there, by its SHA-256, so nothing excuses the failure.
func droppedFrom(text string, set []state.Package, gone func([]state.Package) ([]state.Package, error), cached func(state.Package) bool) (string, error) {
	failed, ok := failedPool(text, set)
	if !ok || len(failed) == 0 {
		return "", nil
	}
	dropped, err := gone(failed)
	if err != nil || len(dropped) != len(failed) {
		return "", err
	}
	names := make([]string, 0, len(dropped))
	var held []string
	for _, p := range dropped {
		name := p.Name + " " + p.Version + " (" + p.Arch + ")"
		names = append(names, name)
		if cached(p) {
			held = append(held, name)
		}
	}
	them := func(of []string) string {
		if len(of) == 1 {
			return "it"
		}
		return "them"
	}
	if len(held) > 0 {
		return "", errors.New("Ubuntu's archive no longer lists " + strings.Join(held, ", ") + ", which devvm's package cache holds, and the build didn't take " + them(held) + " from there")
	}
	return "Ubuntu's archive no longer lists " + strings.Join(names, ", ") + ", and devvm's package cache doesn't hold " + them(names), nil
}

// staleRecord says why the cached base whose record is at record is
// stale for the live archive at archive, as f reads it (its key, its
// architecture, its time), "" when it isn't. A record it can't read is
// stale, as the cache is then broken; a live archive it can't read fails
// it, as the cache can't then be shown current.
func staleRecord(ctx context.Context, f *ubuntu.Finder, record, archive string) (string, error) {
	set, changing, err := recordLists(f.Assets, record, f.Now())
	if err != nil {
		return "its record can't be read: " + err.Error(), nil //nolint:nilerr // a broken cache: build again
	}
	return goneLive(ctx, f, set, changing, archive)
}

// goneLive says which package of set that changing, the SHA-256s of the
// packages a snapshot's lists of -updates and -security name, holds the
// live archive at archive, as f reads it, no longer lists, so that apt
// could get it only from the snapshot service; "" when it lists them all.
func goneLive(ctx context.Context, f *ubuntu.Finder, set []state.Package, changing map[string]bool, archive string) (string, error) {
	live, err := liveLists(ctx, f, archive)
	if err != nil {
		return "", err
	}
	if p, ok := goneFrom(set, changing, live); ok {
		return "Ubuntu's archive no longer lists " + p.Name + " " + p.Version + " (" + p.Arch + ")", nil
	}
	return "", nil
}

// staleSnapshot says why set, packages a build at the snapshot at
// recorded, can't all come from the live archive at archive, as f reads
// it: Ubuntu's archive no longer lists one that the snapshot's -updates
// or -security listed, by devvm's own copies of its files in images
// (storedLists). "" when it lists them all.
func staleSnapshot(ctx context.Context, f *ubuntu.Finder, images, at string, set []state.Package, archive string) (string, error) {
	gone, err := snapshotDropped(ctx, f, images, at, set, archive)
	if len(gone) == 0 || err != nil {
		return "", err
	}
	p := gone[0]
	return "Ubuntu's archive no longer lists " + p.Name + " " + p.Version + " (" + p.Arch + ")", nil
}

// snapshotDropped is every package of set, packages a build at the
// snapshot at recorded, that the snapshot's -updates or -security listed,
// by devvm's own copies of its files in images (storedLists), and the
// live archive at archive, as f reads it once, no longer lists.
func snapshotDropped(ctx context.Context, f *ubuntu.Finder, images, at string, set []state.Package, archive string) ([]state.Package, error) {
	releases, lists, err := storedLists(f, images, at)
	if err != nil {
		return nil, fmt.Errorf("devvm's copies of the snapshot %s: %w", at, err)
	}
	changed, err := changing(state.PackageSet{Packages: set}, releases, lists)
	if err != nil {
		return nil, err
	}
	live, err := liveLists(ctx, f, archive)
	if err != nil {
		return nil, err
	}
	var gone []state.Package
	for _, p := range set {
		if changed[p.SHA256] && !live[p.SHA256] {
			gone = append(gone, p)
		}
	}
	return gone, nil
}

// storedLists reads devvm's own copies of the files of the snapshot at,
// kept in the snapshots folder of images: the InRelease files of every
// pocket its record (at.json) names, each by its SHA-256 and signed by
// Ubuntu's archive key (f's assets) at f's now, and the package lists of
// f's architecture that those of -updates and -security name, each by its
// SHA-256 and size. devvm keeps each one in gzip under the SHA-256 of the
// file unpacked.
func storedLists(f *ubuntu.Finder, images, at string) ([]ubuntu.Release, []pkgList, error) {
	dir := filepath.Join(images, "snapshots")
	b, err := os.ReadFile(filepath.Join(dir, at+".json"))
	if err != nil {
		return nil, nil, err
	}
	var pin state.SnapshotPin
	if err := json.Unmarshal(b, &pin); err != nil {
		return nil, nil, err
	}
	open := func(sum string) (*gzip.Reader, func(), error) {
		file, err := os.Open(filepath.Join(dir, sum+".gz"))
		if err != nil {
			return nil, nil, err
		}
		zr, err := gzip.NewReader(file)
		if err != nil {
			_ = file.Close()
			return nil, nil, err
		}
		return zr, func() { _ = file.Close() }, nil
	}
	var releases []ubuntu.Release
	var lists []pkgList
	for _, suite := range slices.Sorted(maps.Keys(pin.InRelease)) {
		sum := pin.InRelease[suite]
		zr, done, err := open(sum)
		if err != nil {
			return nil, nil, err
		}
		b, err := fetch.ReadCapped(zr, inReleaseMax)
		done()
		if err != nil {
			return nil, nil, err
		}
		if h := sha256.Sum256(b); hex.EncodeToString(h[:]) != sum {
			return nil, nil, errors.New("the copy of " + suite + "'s InRelease isn't the file of its SHA-256")
		}
		r, err := ubuntu.VerifyRelease(f.Assets, b, f.Now())
		if err != nil {
			return nil, nil, err
		}
		releases = append(releases, r)
		if !slices.Contains(ubuntu.RequiredSuites(), suite) {
			continue
		}
		for _, want := range r.ListsFor(f.Arch) {
			if want.Size == 0 {
				continue
			}
			zr, done, err := open(want.SHA256)
			if err != nil {
				return nil, nil, err
			}
			l, err := readList(zr)
			done()
			if err != nil {
				return nil, nil, err
			}
			if l.sum != want.SHA256 || l.size != want.Size {
				return nil, nil, errors.New("the copy of " + suite + "/" + want.Path + " isn't the list its InRelease names")
			}
			lists = append(lists, l)
		}
	}
	return releases, lists, nil
}

// pkgList is a package list read: its SHA-256 and size, and the SHA-256
// of each package it names.
type pkgList struct {
	sum  string
	size int64
	pkgs map[string]bool
}

// counted is a hash that counts what it's given.
type counted struct {
	hash.Hash
	n int64
}

func (c *counted) Write(p []byte) (int, error) {
	c.n += int64(len(p))
	return c.Hash.Write(p)
}

// readList reads r, a package list, no further than listMax.
func readList(r io.Reader) (pkgList, error) {
	h := &counted{Hash: sha256.New()}
	tee := io.TeeReader(io.LimitReader(r, listMax+1), h)
	l := pkgList{pkgs: map[string]bool{}}
	err := ubuntu.Entries(tee, listLineMax, listEntryMax, func(_ string, f map[string]string) error {
		if s := f["SHA256"]; s != "" {
			l.pkgs[s] = true
		}
		return nil
	})
	if err != nil {
		return pkgList{}, err
	}
	if _, err := io.Copy(io.Discard, tee); err != nil {
		return pkgList{}, err
	}
	if h.n > listMax {
		return pkgList{}, errors.New("a package list over its cap")
	}
	l.sum, l.size = hex.EncodeToString(h.Sum(nil)), h.n
	return l, nil
}

// recordLists reads the record at name, a tar in gzip as devvm-basebuild
// writes it: its packages (packages.json), and the SHA-256 of each
// package that its lists of -updates and -security name, each list told
// apart by the InRelease files beside it, signed by Ubuntu's archive key
// (in assets) at now.
func recordLists(assets fs.FS, name string, now time.Time) ([]state.Package, map[string]bool, error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = f.Close() }()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return nil, nil, err
	}
	var set state.PackageSet
	var releases []ubuntu.Release
	var lists []pkgList
	tr := tar.NewReader(zr)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, nil, err
		}
		switch n := path.Clean(h.Name); {
		case n == "packages.json":
			b, err := fetch.ReadCapped(tr, recordSetMax)
			if err != nil {
				return nil, nil, err
			}
			if err := json.Unmarshal(b, &set); err != nil {
				return nil, nil, err
			}
		case strings.HasSuffix(n, ".InRelease"):
			b, err := fetch.ReadCapped(tr, inReleaseMax)
			if err != nil {
				return nil, nil, err
			}
			r, err := ubuntu.VerifyRelease(assets, b, now)
			if err != nil {
				return nil, nil, err
			}
			releases = append(releases, r)
		case strings.HasSuffix(n, ".Packages"):
			l, err := readList(tr)
			if err != nil {
				return nil, nil, err
			}
			lists = append(lists, l)
		}
	}
	pkgs, err := changing(set, releases, lists)
	if err != nil {
		return nil, nil, err
	}
	return set.Packages, pkgs, nil
}

// changing is the SHA-256 of each package that lists of -updates and
// -security name, each list counted when an InRelease of one of those
// pockets names it. It fails for a set with no packages or with one
// missing any of its fields, a list no InRelease names, and a record
// without both pockets' InRelease files or with no package in their
// lists, as a real record always has -updates packages: a check that
// could never find one gone would keep the cache for good.
func changing(set state.PackageSet, releases []ubuntu.Release, lists []pkgList) (map[string]bool, error) {
	if len(set.Packages) == 0 || slices.ContainsFunc(set.Packages, func(p state.Package) bool { return !p.Valid() }) {
		return nil, errors.New("the record names no package, or one without its name, version, architecture, SHA-256 or size")
	}
	for _, suite := range ubuntu.RequiredSuites() {
		if !slices.ContainsFunc(releases, func(r ubuntu.Release) bool { return r.Suite == suite }) {
			return nil, errors.New("the record has no InRelease of " + suite)
		}
	}
	out := map[string]bool{}
	for _, l := range lists {
		named := func(r ubuntu.Release) bool { return len(r.Lists(l.sum, l.size)) > 0 }
		if !slices.ContainsFunc(releases, named) {
			return nil, errors.New("a package list that no InRelease of the record names")
		}
		if slices.ContainsFunc(releases, func(r ubuntu.Release) bool {
			return named(r) && slices.Contains(ubuntu.RequiredSuites(), r.Suite)
		}) {
			maps.Copy(out, l.pkgs)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("the record's lists of -updates and -security name no package")
	}
	return out, nil
}

// liveLists is the SHA-256 of each package the live archive at archive
// lists for f's architecture in -updates and -security, each pocket's
// InRelease and each list's gzip checked as the daily kernel check
// checks them (LiveRelease, LiveList), and each list unpacked to the one
// its InRelease names.
func liveLists(ctx context.Context, f *ubuntu.Finder, archive string) (map[string]bool, error) {
	live := map[string]bool{}
	for _, suite := range ubuntu.RequiredSuites() {
		r, err := f.LiveRelease(ctx, archive, suite)
		if err != nil {
			return nil, err
		}
		for _, want := range r.ListsFor(f.Arch) {
			if want.Size == 0 {
				continue
			}
			gz, err := f.LiveList(ctx, archive, r, want)
			if err != nil {
				return nil, err
			}
			zr, err := gzip.NewReader(bytes.NewReader(gz))
			if err != nil {
				return nil, err
			}
			l, err := readList(zr)
			if err != nil {
				return nil, err
			}
			if l.sum != want.SHA256 || l.size != want.Size {
				return nil, errors.New(suite + "/" + want.Path + ".gz doesn't unpack to the list its InRelease names")
			}
			maps.Copy(live, l.pkgs)
		}
	}
	return live, nil
}
