package cosign

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/devvmhq/devvm/internal/minisign"
)

// The manifests the co-signer signs, and their bounds: what CI uploads is
// read only up to these, so a draft can't make it hold more.
const (
	sumsName     = "SHA256SUMS"
	indexName    = "base-index.json"
	maxManifest  = 1 << 20
	maxSig       = 4 << 10
	maxFiles     = 64
	legacySig    = "SHA256SUMS.minisig"
	maxBaseAhead = 31 * 24 * time.Hour
)

// A Manifest is what a draft's files are checked against: SHA256SUMS
// for a release, base-index.json for a base. It's signed whole, with the
// trusted comment its kind gives its subject.
type Manifest struct {
	Kind minisign.Kind
	// Name is the manifest's file, and Subject what its signatures'
	// trusted comment names: a release's version, or a base's format,
	// serial and expiry.
	Name, Subject string
	// Data is the manifest's bytes, as downloaded: what's checked and
	// signed, never anything read again.
	Data []byte
	// Files are the files it lists, by name, each with its SHA-256.
	Files map[string]string
}

// fileName is a release or base file's name as a manifest may list it:
// no folder, no leading dot, nothing a URL would need to escape.
var fileName = regexp.MustCompile(`^[A-Za-z0-9_+-][A-Za-z0-9._+-]{0,127}$`)

// reserved is whether a manifest may not list name: a manifest's own,
// or a signature's, which the co-signer uploads beside it, so a listed
// file can never stand in for one.
func reserved(name string) bool {
	return name == sumsName || name == indexName || strings.HasSuffix(name, ".minisig")
}

// hexSum is a SHA-256 as SHA256SUMS and the index write it.
var hexSum = regexp.MustCompile(`^[0-9a-f]{64}$`)

// ParseSums reads a release's SHA256SUMS, as GoReleaser and release.sh
// write it: a line for each file, its SHA-256 then two spaces and its
// name, each name once, and nothing else.
func ParseSums(version string, data []byte) (Manifest, error) {
	if len(data) > maxManifest {
		return Manifest{}, fmt.Errorf("%s is over %d bytes", sumsName, maxManifest)
	}
	m := Manifest{Kind: minisign.Release, Name: sumsName, Subject: version, Data: data, Files: map[string]string{}}
	if len(data) == 0 || data[len(data)-1] != '\n' {
		return Manifest{}, fmt.Errorf("%s doesn't end with a line", sumsName)
	}
	for _, line := range strings.Split(string(data[:len(data)-1]), "\n") {
		sum, name, ok := strings.Cut(line, "  ")
		if !ok || !hexSum.MatchString(sum) || !fileName.MatchString(name) {
			return Manifest{}, fmt.Errorf("%s has a line that isn't a SHA-256 and a file's name: %q", sumsName, line)
		}
		if _, dup := m.Files[name]; dup {
			return Manifest{}, fmt.Errorf("%s lists %s twice", sumsName, name)
		}
		if reserved(name) {
			return Manifest{}, fmt.Errorf("%s lists %s, a manifest's or a signature's name, which only the co-signer uploads", sumsName, name)
		}
		m.Files[name] = sum
	}
	if len(m.Files) > maxFiles {
		return Manifest{}, fmt.Errorf("%s lists %d files, over %d", sumsName, len(m.Files), maxFiles)
	}
	return m, nil
}

// A BaseIndex is a published base's index, base-index.json: every
// architecture's files, the Ubuntu snapshot and the commit they were
// built from, a serial that only goes up, and the day it expires.
type BaseIndex struct {
	// Format is the base's format, which a devvm reads only when it
	// knows it; the serial goes up within a format.
	Format int `json:"format"`
	// Serial is this index's number, the release base-<serial>'s.
	Serial uint64 `json:"serial"`
	// Expires is the last day devvm takes the index, YYYY-MM-DD in UTC:
	// from the start of the next day it's refused.
	Expires string `json:"expires"`
	// Commit is the devvm commit whose scripts built it, and Snapshot
	// the snapshot.ubuntu.com time its packages are from, as that
	// archive's URLs write it (20261128T000000Z).
	Commit   string `json:"commit"`
	Snapshot string `json:"snapshot"`
	// MinDevvm is the oldest devvm release that can boot it.
	MinDevvm string     `json:"min_devvm"`
	Files    []BaseFile `json:"files"`
}

// A BaseFile is one of a base's files, for one architecture: its EROFS
// image or its kernel.
type BaseFile struct {
	Arch   string `json:"arch"`
	Role   string `json:"role"`
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// Subject is what i's signatures' trusted comment names: its format, its
// serial and its expiry, so every field that decides whether devvm takes
// it is signed in the comment as well as in the file, and must agree.
func (i BaseIndex) Subject() string {
	return strconv.Itoa(i.Format) + " " + strconv.FormatUint(i.Serial, 10) + " " + i.Expires
}

// snapshotTime is how snapshot.ubuntu.com's URLs write a time.
const snapshotTime = "20060102T150405Z"

// ParseIndex reads a base's index and checks it, at now: its form
// (parseIndex), an expiry no earlier than now's day and no more than 31
// days ahead (a base is re-signed well inside its 30 days), and a
// snapshot no more than maxAge old and not ahead of now. The snapshot's
// bound is what keeps users off an old base: the expiry alone doesn't,
// as a base is re-signed with a new expiry whenever its files are ones
// the co-signer checked, so a stolen CI key could otherwise keep users on
// one snapshot, missing every update since, for as long as it signs.
func ParseIndex(data []byte, now time.Time, maxAge time.Duration) (BaseIndex, Manifest, error) {
	i, m, err := parseIndex(data)
	if err != nil {
		return BaseIndex{}, Manifest{}, err
	}
	exp, _ := time.Parse(time.DateOnly, i.Expires) // parseIndex checked it
	snap, _ := time.Parse(snapshotTime, i.Snapshot)
	switch {
	case !exp.AddDate(0, 0, 1).After(now):
		return BaseIndex{}, Manifest{}, fmt.Errorf("%s expired at the end of %s", indexName, i.Expires)
	case exp.Sub(now) > maxBaseAhead:
		return BaseIndex{}, Manifest{}, fmt.Errorf("%s expires on %s, more than 31 days ahead", indexName, i.Expires)
	case snap.After(now):
		return BaseIndex{}, Manifest{}, fmt.Errorf("%s's snapshot %s is ahead of now", indexName, i.Snapshot)
	case now.Sub(snap) > maxAge:
		return BaseIndex{}, Manifest{}, fmt.Errorf("%s's snapshot %s is more than %d days old, so the base would miss the updates since", indexName, i.Snapshot, int(maxAge.Hours()/24))
	}
	return i, m, nil
}

// indexSubject is the subject of the index data, whatever its expiry and
// snapshot's age, or "" when it isn't an index: what an old signature of
// the co-signer's on it names.
func indexSubject(data []byte) string {
	_, m, err := parseIndex(data)
	if err != nil {
		return ""
	}
	return m.Subject
}

// parseIndex reads a base's index and checks its form: the fields it
// knows and no others, a serial, a format, an expiry and a snapshot time,
// a commit, and each file once, with an architecture, a role, a name and
// a SHA-256.
func parseIndex(data []byte) (BaseIndex, Manifest, error) {
	if len(data) > maxManifest {
		return BaseIndex{}, Manifest{}, fmt.Errorf("%s is over %d bytes", indexName, maxManifest)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var i BaseIndex
	if err := dec.Decode(&i); err != nil {
		return BaseIndex{}, Manifest{}, fmt.Errorf("reading %s: %w", indexName, err)
	}
	if dec.More() {
		return BaseIndex{}, Manifest{}, fmt.Errorf("%s holds more than one value", indexName)
	}
	_, expErr := time.Parse(time.DateOnly, i.Expires)
	_, snapErr := time.Parse(snapshotTime, i.Snapshot)
	switch {
	case i.Format < 1 || i.Serial == 0:
		return BaseIndex{}, Manifest{}, fmt.Errorf("%s has no format or serial", indexName)
	case expErr != nil:
		return BaseIndex{}, Manifest{}, fmt.Errorf("%s's expiry isn't YYYY-MM-DD: %q", indexName, i.Expires)
	case snapErr != nil:
		return BaseIndex{}, Manifest{}, fmt.Errorf("%s's snapshot isn't a snapshot.ubuntu.com time, YYYYMMDDTHHMMSSZ: %q", indexName, i.Snapshot)
	case !regexp.MustCompile(`^[0-9a-f]{40}$`).MatchString(i.Commit):
		return BaseIndex{}, Manifest{}, fmt.Errorf("%s's commit isn't a commit's SHA-1: %q", indexName, i.Commit)
	case len(i.Files) == 0 || len(i.Files) > maxFiles:
		return BaseIndex{}, Manifest{}, fmt.Errorf("%s lists %d files", indexName, len(i.Files))
	}
	m := Manifest{Kind: minisign.Base, Name: indexName, Subject: i.Subject(), Data: data, Files: map[string]string{}}
	for _, f := range i.Files {
		if !slices.Contains([]string{"arm64", "amd64"}, f.Arch) || !slices.Contains([]string{"image", "kernel"}, f.Role) ||
			!fileName.MatchString(f.Name) || reserved(f.Name) || !hexSum.MatchString(f.SHA256) || f.Size <= 0 {
			return BaseIndex{}, Manifest{}, fmt.Errorf("%s has a file that isn't one: %+v", indexName, f)
		}
		if _, dup := m.Files[f.Name]; dup {
			return BaseIndex{}, Manifest{}, fmt.Errorf("%s lists %s twice", indexName, f.Name)
		}
		m.Files[f.Name] = f.SHA256
	}
	return i, m, nil
}

// sha256Hex is data's SHA-256, in hex, as a manifest writes it.
func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// sortedKeys is m's keys, sorted: a manifest's files, in order.
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// errVersion is a release's version that isn't one release.sh builds.
var errVersion = errors.New("not a release's version, x.y.z or x.y.z-<word>.N")

// A version is a release's, x.y.z, or a prerelease's, x.y.z-<word>.N, as
// release.sh takes them.
type version struct {
	n    [3]uint64
	word string
	pre  uint64
	raw  string
}

// parseVersion reads v as release.sh's valid_version does.
func parseVersion(v string) (version, error) {
	m := regexp.MustCompile(`^(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})(?:-([a-z]+)\.(0|[1-9][0-9]{0,8}))?$`).FindStringSubmatch(v)
	if m == nil {
		return version{}, fmt.Errorf("%q: %w", v, errVersion)
	}
	var out version
	out.raw = v
	for i := range 3 {
		out.n[i] = digits(m[i+1])
	}
	if m[4] != "" {
		out.word, out.pre = m[4], digits(m[5])
	}
	return out, nil
}

// digits is the number that s, nine decimal digits at most, writes.
func digits(s string) uint64 {
	var n uint64
	for i := range len(s) {
		n = n*10 + uint64(s[i]-'0')
	}
	return n
}

// prerelease is whether v is a prerelease's.
func (v version) prerelease() bool { return v.word != "" }

// compare is -1, 0 or 1 as v is older than, the same as or newer than o:
// numbers as numbers, a prerelease before its release, words as text,
// then their numbers, as publish.sh's newer orders them.
func (v version) compare(o version) int {
	if c := slices.Compare(v.n[:], o.n[:]); c != 0 {
		return c
	}
	switch {
	case v.prerelease() != o.prerelease():
		if v.prerelease() {
			return -1
		}
		return 1
	case v.word != o.word:
		return strings.Compare(v.word, o.word)
	}
	return cmp.Compare(v.pre, o.pre)
}
