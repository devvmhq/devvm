package vm

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/devvmhq/devvm/assets"
	"github.com/devvmhq/devvm/internal/baseindex"
	"github.com/devvmhq/devvm/internal/build"
	"github.com/devvmhq/devvm/internal/build/buildtest"
	"github.com/devvmhq/devvm/internal/minisign"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/state"
)

// A release before 0.2.1 left no published.json, which reads as no
// published base accepted, so the first index it checks is held to its
// signatures and dates alone, then its serial recorded there: whatever it
// says of this devvm (here, no root for it), an older index is refused
// from then on. 0.2.1's records the index it downloaded base from, so an
// index older than that one is refused as a replay, and the record stays
// as 0.2.1 wrote it.
func TestFixturesPublished(t *testing.T) {
	for _, c := range fixtureCopies(t) {
		t.Run(c.name(), func(t *testing.T) {
			was, err := state.ReadPublished(c.dirs)
			switch {
			case errors.Is(err, fs.ErrNotExist):
			case err != nil:
				t.Fatalf("published.json: %v", err)
			case c.release == "0.2.1":
				checkPublishedKept(t, c, was)
				return
			default:
				t.Fatalf("%s left a published.json, which only 0.2.1 has: %+v", c.release, was)
			}
			_, err = fixtureNewest(t, c)
			if pe, ok := errors.AsType[*build.PublishedError](err); !ok || pe.Reason != build.PublishedNone {
				t.Fatalf("Newest = %v, want no root for this devvm", err)
			}
			// Its serial: its snapshot waits for a download that took it.
			if got, err := state.ReadPublished(c.dirs); err != nil || got.Serial != otherRootIndex().Serial || got.Snapshot != "" {
				t.Errorf("published.json: %+v, %v", got, err)
			}
		})
	}
}

// checkPublishedKept checks 0.2.1's published.json, was: the serial,
// snapshot and index of the base it downloaded, which an older index
// can't replace.
func checkPublishedKept(t *testing.T, c fixtureCopy, was state.Published) {
	t.Helper()
	if was.Serial != 20261217183130 || was.Snapshot != "20261217T170000Z" || len(was.Index) != 64 || was.Read.IsZero() {
		t.Fatalf("published.json: %+v", was)
	}
	before, err := os.ReadFile(c.dirs.Published())
	if err != nil {
		t.Fatal(err)
	}
	_, err = fixtureNewest(t, c)
	if pe, ok := errors.AsType[*build.PublishedError](err); !ok || pe.Reason != build.PublishedRefused || !strings.Contains(err.Error(), "replayed") {
		t.Fatalf("Newest = %v, want the older index refused as a replay", err)
	}
	if after, _ := os.ReadFile(c.dirs.Published()); string(after) != string(before) {
		t.Errorf("published.json changed:\n%s\n0.2.1 wrote\n%s", after, before)
	}
}

// fixtureNewest is the newest published base for c's state, from a base
// server of the test's own that publishes otherRootIndex alone, signed
// with base keys of its own.
func fixtureNewest(t *testing.T, c fixtureCopy) (build.Published, error) {
	t.Helper()
	srv := buildtest.NewBaseServer(t)
	if err := os.MkdirAll(c.dirs.TrustedCAs(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(c.dirs.TrustedCAs(), "base-server.pem"), srv.CA(), 0o600); err != nil {
		t.Fatal(err)
	}
	keys := buildtest.NewBaseSigners()
	i := otherRootIndex()
	data, _ := json.Marshal(i) // strings, numbers and slices of them: it can't fail
	files := keys.Sign(data, i.Subject(), minisign.CI, minisign.Cosign)
	files[baseindex.Name] = data
	srv.Publish(baseindex.Tag(i.Serial), files)
	e := &build.Env{
		Dirs: c.dirs, Assets: assets.FS, Arch: "arm64", Reporter: &msg.Fake{}, BaseURL: srv.URL, BaseKeys: keys.Public(),
		Now: func() time.Time { return time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC) },
	}
	return build.PublishedBases{Env: e}.Newest(t.Context())
}

// otherRootIndex is a good index whose one root is no devvm's.
func otherRootIndex() baseindex.Index {
	const serial = 20261209031700
	tag := baseindex.Tag(serial)
	file := func(role, key string) baseindex.File {
		return baseindex.File{
			Role: role, Name: baseindex.FileName(role, key, "amd64"), Tag: tag, SHA256: strings.Repeat("a", 64), Size: 1,
			Contents: []baseindex.Inner{{Name: "inner", SHA256: strings.Repeat("b", 64), Size: 1}},
		}
	}
	return baseindex.Index{
		Format: 1, Serial: serial, Expires: "2027-01-08", Snapshot: "20261209T000000Z",
		Roots: []baseindex.Root{{
			Key: "abcdefabcdef", Arch: "amd64", Kernel: "0123456789ab", Tag: "v0.2.1", Commit: strings.Repeat("c", 40),
			Files: []baseindex.File{file(baseindex.RoleBase, "abcdefabcdef"), file(baseindex.RoleRecord, "abcdefabcdef")},
		}},
		Kernels: []baseindex.Kernel{{
			Key: "0123456789ab", Arch: "amd64", PackageVersion: "7.0.0-44.44", Release: "7.0.0-44-generic", Busybox: "1:1.37.0-6ubuntu1",
			Files: []baseindex.File{file(baseindex.RoleKernel, "0123456789ab")},
		}},
	}
}
