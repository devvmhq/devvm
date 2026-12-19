package upgrade

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/xml"
	"errors"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/devvmhq/devvm/internal/fetch"
	"github.com/devvmhq/devvm/internal/minisign"
	"github.com/devvmhq/devvm/internal/msg"
)

// Repo is devvm's repository, whose GitHub releases devvm upgrade
// installs from, as install.sh does.
const Repo = "https://github.com/devvmhq/devvm"

// Caps on what a release's server sends before it's checked.
const (
	sumsCap      = 64 << 10
	signatureCap = 4 << 10
	// feedCap is the releases feed's: its few newest releases' notes.
	feedCap = 2 << 20
	// feedProbes is how many of the feed's versions are asked whether
	// they're published at most: GitHub's feed lists ten.
	feedProbes = 10
	// archiveCap is an archive's: devvm's binary and three text files
	// are far less.
	archiveCap = 256 << 20
	// timeout is each request's, a download's body included.
	timeout = 10 * time.Minute
)

// A Source is where releases come from: a repository's GitHub releases,
// at URL (Repo, or a test's server), over Client, which follows redirects
// over HTTPS only.
type Source struct {
	URL    string
	Client *fetch.Client
	// Keys are the release keys' public halves, by role, two of which
	// sign each release's SHA256SUMS (checkSums); none when this devvm
	// has none.
	Keys map[minisign.Role]string
	// Key is the old release key's public half, which also signs each
	// release while releases bridge from it (legacy.go); "" when this
	// devvm has none.
	Key string
}

// NewSource returns the source at url, Repo when it's "", with the
// release keys and the old release key, over an HTTPS-only client on n.
func NewSource(n fetch.Net, url string, keys map[minisign.Role]string, key string) Source {
	if url == "" {
		url = Repo
	}
	return Source{URL: strings.TrimSuffix(url, "/"), Client: fetch.NewClient(n, timeout, fetch.HTTPSOnly), Keys: keys, Key: key}
}

// at is where s is read, which messages name, and whether that's a mirror
// (fetch.Client.At).
func (s Source) at() (address string, mirrored bool) { return s.Client.At(s.URL) }

// noLatest is the failure to find a newest release, where s was read.
func (s Source) noLatest() msg.M {
	at, _ := s.at()
	return msg.UpgradeNoLatest(at)
}

// Latest returns the newest release's version, from where the
// repository's releases/latest goes, as install.sh reads it: no API, so
// no rate limit. GitHub's releases/latest skips prereleases, and a
// prerelease there anyway is refused, so it's never installed or
// announced as the newest release. A mirror may follow that redirect
// itself and show only the page, so through one it's the releases feed's
// newest that isn't a prerelease.
func (s Source) Latest(ctx context.Context) (string, error) {
	if _, mirrored := s.at(); mirrored {
		_, latest, err := s.feed(ctx)
		if err == nil && latest == "" {
			err = s.noLatest().Because(errors.New("the releases feed lists no published release but prereleases"))
		}
		return latest, err
	}
	end, err := fetch.Resolve(ctx, s.Client, s.URL+"/releases/latest")
	if err != nil {
		return "", s.noLatest().Because(err)
	}
	_, v, ok := strings.Cut(end, "/releases/tag/v")
	if !ok || !Valid(v) {
		return "", s.noLatest()
	}
	if Prerelease(v) {
		return "", s.noLatest().Because(errors.New("releases/latest is the prerelease " + v))
	}
	return v, nil
}

// Newest returns the newest published release's version, prereleases
// included, as Homebrew's devvm-rc follows them, from the repository's
// releases feed (releases.atom), which lists the newest releases,
// prereleases and drafts among them, and needs no API either.
func (s Source) Newest(ctx context.Context) (string, error) {
	newest, _, err := s.feed(ctx)
	return newest, err
}

// Find returns the newest release's version for an install that follows
// prereleases (Newest) or doesn't (Latest).
func (s Source) Find(ctx context.Context, prereleases bool) (string, error) {
	if prereleases {
		return s.Newest(ctx)
	}
	return s.Latest(ctx)
}

// atomFeed is what devvm reads of a releases feed: each entry's links,
// one of them the release's page, releases/tag/v<version>.
type atomFeed struct {
	Entries []struct {
		Links []struct {
			Href string `xml:"href,attr"`
		} `xml:"link"`
	} `xml:"entry"`
}

// feed reads the releases feed: the newest published release,
// prereleases included, and the newest published one that isn't a
// prerelease, "" when the feed lists none. The feed lists a release as
// soon as its tag is pushed, while the release is still a draft, so each
// version counts only once it's published, newest first, which takes one
// request for each version it passes over or finds: one or two, and one
// more for each draft, feedProbes at most.
func (s Source) feed(ctx context.Context) (newest, latest string, err error) {
	vs, err := s.feedVersions(ctx)
	if err != nil {
		return "", "", err
	}
	probes := 0
	for _, v := range vs {
		if newest != "" && Prerelease(v) {
			continue // only the newest release that isn't one is left to find
		}
		if probes++; probes > feedProbes {
			break
		}
		ok, err := s.published(ctx, v)
		if err != nil {
			return "", "", s.noLatest().Because(err)
		}
		if !ok {
			continue
		}
		newest = cmp.Or(newest, v)
		if !Prerelease(v) {
			latest = v
			break
		}
	}
	switch {
	case newest == "" && probes > feedProbes:
		return "", "", s.noLatest().Because(errors.New("none of the releases feed's newest versions is published"))
	case newest == "":
		return "", "", s.noLatest().Because(errors.New("the releases feed lists no published release"))
	}
	return newest, latest, nil
}

// feedVersions reads the releases feed's versions, newest first, each
// once.
func (s Source) feedVersions(ctx context.Context) ([]string, error) {
	body, err := fetch.Get(ctx, s.Client, s.URL+"/releases.atom", feedCap)
	if err != nil {
		return nil, s.noLatest().Because(err)
	}
	var f atomFeed
	if err := xml.Unmarshal(body, &f); err != nil {
		return nil, s.noLatest().Because(err)
	}
	var vs []string
	for _, e := range f.Entries {
		for _, l := range e.Links {
			if _, v, ok := strings.Cut(l.Href, "/releases/tag/v"); ok && Valid(v) {
				vs = append(vs, v)
			}
		}
	}
	slices.SortFunc(vs, func(a, b string) int { return Compare(b, a) })
	return slices.Compact(vs), nil
}

// published reports whether version's release is published: whether its
// SHA256SUMS is there, which a HEAD asks without downloading it. GitHub
// has a draft's tag page but none of its files for anyone but the
// repository's maintainers, so a draft's SHA256SUMS isn't found (404),
// and nor is the SHA256SUMS of a version with no release. Any other
// failure, such as offline, is returned. A mirror is asked for the file
// itself, as it may not answer a HEAD for one it hasn't kept yet, and may
// keep that answer.
func (s Source) published(ctx context.Context, version string) (bool, error) {
	sums := s.URL + "/releases/download/v" + version + "/" + sumsName
	var err error
	if s.Client.Mirrored() { // even by GitHub's redirect to its files' host
		_, err = fetch.Get(ctx, s.Client, sums, sumsCap)
	} else {
		_, err = fetch.Resolve(ctx, s.Client, sums)
	}
	switch {
	case err == nil:
		return true, nil
	case fetch.Gone(err):
		return false, nil
	}
	return false, err
}

// Archive is the name of version's archive for the platform this devvm
// runs on, as .goreleaser.yaml names it, without .tar.gz.
func Archive(version string) string {
	return "devvm-" + version + "-" + runtime.GOOS + "-" + runtime.GOARCH
}

// Fetch downloads version's archive for this platform into dir and
// returns its path, once it's checked: SHA256SUMS's signatures first,
// two of the three release keys' for version, or while releases bridge
// from it, the old release key's (checkSums), then the archive's SHA-256
// against its line in SHA256SUMS. Nothing unchecked is left in dir.
func (s Source) Fetch(ctx context.Context, version, dir string) (string, error) {
	keys, old, err := s.keys()
	if err != nil {
		return "", err
	}
	base := s.URL + "/releases/download/v" + version
	sums, err := fetch.Get(ctx, s.Client, base+"/"+sumsName, sumsCap)
	if err != nil {
		return "", msg.UpgradeDownloadFailed(sumsName, version).Because(err)
	}
	if err := s.checkSums(ctx, base, version, sums, keys, old); err != nil {
		return "", err
	}
	name := Archive(version) + ".tar.gz"
	want, ok := sumOf(sums, name)
	if !ok {
		return "", msg.UpgradeNoArchive(name, version)
	}
	path := filepath.Join(dir, name)
	if err := fetch.Download(ctx, s.Client, base+"/"+name, path, want, archiveCap); err != nil {
		if errors.Is(err, fetch.ErrChecksum) {
			return "", msg.UpgradeBadChecksum(name, version).Because(err)
		}
		return "", msg.UpgradeDownloadFailed(name, version).Because(err)
	}
	return path, nil
}

// sumOf is name's SHA-256 in sums, a SHA256SUMS file: the hash of the
// line whose file is name, written as sha256sum writes it.
func sumOf(sums []byte, name string) (string, bool) {
	sc := bufio.NewScanner(bytes.NewReader(sums))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 2 && strings.TrimPrefix(f[1], "*") == name && len(f[0]) == 64 {
			return f[0], true
		}
	}
	return "", false
}
