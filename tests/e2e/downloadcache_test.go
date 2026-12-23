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
	"hash"
	"io"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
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

// pinnedFetch is the start of apt's address of a package it failed to
// fetch in a pinned build: through the pin's list of places, or from the
// snapshot service at the address where nothing answers, as apt names it
// when it's a source of its own.
const pinnedFetch = `Failed to fetch (?:http://127\.0\.0\.1:9/\S*|mirror\+file:\S*/pin\.mirrors)/pool/`

// snapshotFetches is each of text's lines for a package apt failed to
// download in a build whose snapshot service is at the address atRecord
// gives it, where nothing answers, so no place it could reach had the
// file; "" for none.
func snapshotFetches(text string) string {
	re := regexp.MustCompile(`(?m)^.*` + pinnedFetch + `.*$`)
	return strings.Join(re.FindAllString(text, -1), "\n")
}

// notTaken says which packages of set, those an earlier build of the same
// snapshot recorded, apt failed in text to download with the snapshot
// service at the address where nothing answers, though devvm's own
// package cache holds them (cached), each once: a build could take one
// from there, by its SHA-256. "" for none. A package is its pool file:
// the path apt asked for after pool/, its escapes undone, is the Filename
// its entry names, which leaves out an epoch.
func notTaken(text string, set []state.Package, cached func(state.Package) bool) string {
	var names []string
	for _, m := range regexp.MustCompile(pinnedFetch+`(\S+)`).FindAllStringSubmatch(text, -1) {
		file := m[1]
		if u, err := url.PathUnescape(file); err == nil {
			file = u
		}
		i := slices.IndexFunc(set, func(p state.Package) bool { return HasLine(p.Entry, "Filename: pool/"+file) })
		if i < 0 || !cached(set[i]) {
			continue
		}
		if name := set[i].Name + " " + set[i].Version + " (" + set[i].Arch + ")"; !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	switch len(names) {
	case 0:
		return ""
	case 1:
		return names[0] + " is in devvm's package cache, and the build didn't take it from there"
	}
	return strings.Join(names, ", ") + " are in devvm's package cache, and the build didn't take them from there"
}

// cameFrom reads text, what a pinned build printed and its run log, for
// where its packages came from: a note of how many apt took from devvm's
// cache and each that the build says came from elsewhere, and an error
// when it took none from the cache, though a recording at a pin whose
// packages an earlier build recorded finds each of them there, or a
// package came from the snapshot service at the address where nothing
// answers. A replay, which takes only the recorded packages from devvm's
// folder, has nothing to check.
func cameFrom(text string) (string, error) {
	if strings.Contains(text, replayed) {
		return "it replayed the packages its key recorded", nil
	}
	cached := len(regexp.MustCompile(`(?m)^Get:[0-9]+ copy:/mnt/devvm-packages \./ `).FindAllString(text, -1))
	elsewhere := regexp.MustCompile(`(?m)^devvm: \S+ \S+ came from (\S+)$`).FindAllStringSubmatch(text, -1)
	var from []string
	for _, m := range elsewhere {
		if strings.Contains(m[1], "127.0.0.1:9") {
			return "", errors.New("a package came from the snapshot service, which nothing answers for: " + m[0])
		}
		from = append(from, strings.TrimPrefix(m[0], "devvm: "))
	}
	if cached == 0 {
		return "", errors.New("no package came from devvm's package cache")
	}
	note := strconv.Itoa(cached) + " packages came from devvm's package cache"
	if len(from) > 0 {
		note += ", and " + strings.Join(from, ", ")
	}
	return note, nil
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
	live, err := liveLists(ctx, f, archive)
	if err != nil {
		return "", err
	}
	if p, ok := goneFrom(set, changing, live); ok {
		return "Ubuntu's archive no longer lists " + p.Name + " " + p.Version + " (" + p.Arch + ")", nil
	}
	return "", nil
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
