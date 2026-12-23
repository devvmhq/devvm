package gitrepo

import (
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// IndexEntries reads what git ls-files -s does of an index, of each
// version git writes, a gitlink, a long path and the extended flags of
// an intent-to-add entry included, for SHA-1 and SHA-256 repos.
func TestIndexEntries(t *testing.T) {
	for _, format := range []string{"sha1", "sha256"} {
		for _, version := range []string{"2", "3", "4"} {
			t.Run(format+"/v"+version, func(t *testing.T) {
				dir := repo(t)
				if format == "sha256" {
					dir = t.TempDir()
					git(t, dir, "init", "-q", "--object-format=sha256", "-b", "main")
					git(t, dir, "commit", "-q", "--allow-empty", "-m", "one")
				}
				for _, p := range []string{"a", "dir/b", "dir/" + strings.Repeat("long", 60) + "/c", "dir/d"} {
					if err := os.MkdirAll(filepath.Join(dir, filepath.Dir(p)), 0o700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(dir, p), []byte(p), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				git(t, dir, "add", "a", "dir/b", "dir/"+strings.Repeat("long", 60))
				git(t, dir, "add", "-N", "dir/d")
				git(t, dir, "update-index", "--add", "--cacheinfo", "160000,"+git(t, dir, "rev-parse", "HEAD^{commit}")+",sub/s")
				git(t, dir, "update-index", "--index-version", version)
				data, err := os.ReadFile(filepath.Join(dir, ".git", "index")) //nolint:gosec // the test's own
				if err != nil {
					t.Fatal(err)
				}
				size := 20
				if format == "sha256" {
					size = 32
				}
				got, err := IndexEntries(data, size)
				if err != nil {
					t.Fatal(err)
				}
				var want []IndexEntry
				for line := range strings.SplitSeq(git(t, dir, "ls-files", "-s", "-z"), "\x00") {
					info, path, ok := strings.Cut(line, "\t")
					if !ok {
						continue
					}
					mode, err := strconv.ParseUint(strings.Fields(info)[0], 8, 32)
					if err != nil {
						t.Fatal(err)
					}
					want = append(want, IndexEntry{Mode: uint32(mode), Path: path})
				}
				if !slices.Equal(got, want) {
					t.Errorf("entries %v, want %v", got, want)
				}
				if !slices.ContainsFunc(got, func(e IndexEntry) bool { return e.Mode == Gitlink && e.Path == "sub/s" }) {
					t.Errorf("no gitlink in %v", got)
				}
			})
		}
	}
}

// IndexEntries refuses what isn't an index, or is one cut short, rather
// than reading past it.
func TestIndexEntriesRefuses(t *testing.T) {
	dir := repo(t)
	if err := os.WriteFile(filepath.Join(dir, "a"), []byte("a"), 0o600); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "add", "a")
	data, err := os.ReadFile(filepath.Join(dir, ".git", "index")) //nolint:gosec // the test's own
	if err != nil {
		t.Fatal(err)
	}
	for name, b := range map[string][]byte{
		"empty": nil, "not an index": []byte("PACK0000000000"), "cut short": data[:40],
		"a count past its size": append(append([]byte{}, data[:8]...), 0xff, 0xff, 0xff, 0xff),
	} {
		if _, err := IndexEntries(b, 20); err == nil {
			t.Errorf("%s: read", name)
		}
	}
}

// A version 4 index whose prefixes make paths that average more than
// pathMax bytes, each entry's path its last one's and a byte more, is
// refused before its paths take more than that, as a small crafted index
// could otherwise make GiBs of them; one whose paths stay within it reads.
func TestIndexEntriesPathsBounded(t *testing.T) {
	index := func(n int) []byte {
		b := binary.BigEndian.AppendUint32([]byte("DIRC"), 4)
		b = binary.BigEndian.AppendUint32(b, uint32(n)) //nolint:gosec // the test's own small count
		entry := make([]byte, 40+20+2)
		binary.BigEndian.PutUint32(entry[24:28], 0o100644)
		for range n {
			b = append(b, entry...)
			b = append(b, 0, 'a', 0) // strip nothing, add "a"
		}
		return append(b, make([]byte, 20)...)
	}
	got, err := IndexEntries(index(100), 20)
	if err != nil || len(got) != 100 || got[99].Path != strings.Repeat("a", 100) {
		t.Fatalf("100 entries: %d, %v", len(got), err)
	}
	if got, err := IndexEntries(index(10_000), 20); !errors.Is(err, ErrIndex) {
		t.Errorf("10,000 entries, paths of 50 MB: %d read, %v", len(got), err)
	}
}
