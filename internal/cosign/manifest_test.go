package cosign

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

const (
	sumA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	sumB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// ParseSums reads GoReleaser's lines and refuses anything else: a name
// with a folder or a leading dot, a name twice, a short sum, an unended
// line, and more files than a release has.
func TestParseSums(t *testing.T) {
	m, err := ParseSums("0.3.0", []byte(sumA+"  devvm-0.3.0-linux-amd64.tar.gz\n"+sumB+"  install.sh\n"))
	if err != nil {
		t.Fatal(err)
	}
	if m.Files["install.sh"] != sumB || m.Files["devvm-0.3.0-linux-amd64.tar.gz"] != sumA || m.Subject != "0.3.0" || m.Name != sumsName {
		t.Errorf("ParseSums: %+v", m)
	}
	var many strings.Builder
	for i := range maxFiles + 1 {
		many.WriteString(sumA + "  f" + string(rune('a'+i%26)) + strings.Repeat("x", i) + "\n")
	}
	for name, data := range map[string]string{
		"a folder":         sumA + "  ../install.sh\n",
		"a leading dot":    sumA + "  .install.sh\n",
		"twice":            sumA + "  a\n" + sumB + "  a\n",
		"a short sum":      "abc  a\n",
		"upper case":       strings.ToUpper(sumA) + "  a\n",
		"one space":        sumA + " a\n",
		"no newline":       sumA + "  a",
		"empty":            "",
		"a blank line":     sumA + "  a\n\n",
		"too many files":   many.String(),
		"over the size":    strings.Repeat("x", maxManifest+1),
		"binary mode star": sumA + " *a\n",
		"the co-signer's":  sumA + "  SHA256SUMS.cosign.minisig\n",
		"the old key's":    sumA + "  SHA256SUMS.minisig\n",
		"itself":           sumA + "  SHA256SUMS\n",
	} {
		if _, err := ParseSums("0.3.0", []byte(data)); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

// index is a good base index at now, for a test to change.
func index(now time.Time) BaseIndex {
	return BaseIndex{
		Format: 1, Serial: 41, Expires: now.Add(30 * 24 * time.Hour).Format(time.DateOnly),
		Commit: testCommit, Snapshot: "20261201T000000Z", MinDevvm: "0.3.0",
		Files: []BaseFile{
			{Arch: "arm64", Role: "image", Name: "base-arm64.erofs", SHA256: sumA, Size: 10},
			{Arch: "arm64", Role: "kernel", Name: "vmlinux-arm64", SHA256: sumB, Size: 10},
		},
	}
}

func indexJSON(t *testing.T, i BaseIndex) []byte {
	t.Helper()
	b, _ := json.Marshal(i)
	return b
}

// maxSnapshotAge is the tests' bound on a base's snapshot, the config's
// default.
const maxSnapshotAge = 60 * 24 * time.Hour

// ParseIndex takes a good index, whose subject names its format, serial
// and expiry, and refuses one that's expired, too far ahead, unnumbered,
// built from a snapshot that's too old, has a field it doesn't know, or a
// file that isn't one.
func TestParseIndex(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	i, m, err := ParseIndex(indexJSON(t, index(now)), now, maxSnapshotAge)
	if err != nil {
		t.Fatal(err)
	}
	if m.Subject != "1 41 2026-12-31" || i.Subject() != m.Subject || m.Files["vmlinux-arm64"] != sumB || m.Name != indexName {
		t.Errorf("ParseIndex: %+v %+v", i, m)
	}
	// The expiry is the last day the index is taken, in UTC, and a
	// snapshot up to the bound old is taken.
	for name, change := range map[string]func(*BaseIndex){
		"expiring today":      func(i *BaseIndex) { i.Expires = now.Format(time.DateOnly) },
		"a 60-day snapshot":   func(i *BaseIndex) { i.Snapshot = "20261002T120000Z" },
		"a snapshot of today": func(i *BaseIndex) { i.Snapshot = "20261201T115959Z" },
	} {
		good := index(now)
		change(&good)
		if _, _, err := ParseIndex(indexJSON(t, good), now, maxSnapshotAge); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, change := range map[string]func(*BaseIndex){
		"expired":           func(i *BaseIndex) { i.Expires = now.AddDate(0, 0, -1).Format(time.DateOnly) },
		"a 61-day snapshot": func(i *BaseIndex) { i.Snapshot = "20261001T115959Z" },
		"a snapshot ahead":  func(i *BaseIndex) { i.Snapshot = "20261202T000000Z" },
		"a bad snapshot":    func(i *BaseIndex) { i.Snapshot = "2026-12-01" },
		"no snapshot":       func(i *BaseIndex) { i.Snapshot = "" },
		"32 days ahead":     func(i *BaseIndex) { i.Expires = now.Add(32 * 24 * time.Hour).Format(time.DateOnly) },
		"no serial":         func(i *BaseIndex) { i.Serial = 0 },
		"no format":         func(i *BaseIndex) { i.Format = 0 },
		"a bad expiry":      func(i *BaseIndex) { i.Expires = "soon" },
		"no commit":         func(i *BaseIndex) { i.Commit = "main" },
		"no files":          func(i *BaseIndex) { i.Files = nil },
		"a file twice":      func(i *BaseIndex) { i.Files[1].Name = i.Files[0].Name },
		"a bad arch":        func(i *BaseIndex) { i.Files[0].Arch = "riscv64" },
		"a bad role":        func(i *BaseIndex) { i.Files[0].Role = "initrd" },
		"a folder name":     func(i *BaseIndex) { i.Files[0].Name = "a/b" },
		"a signature":       func(i *BaseIndex) { i.Files[0].Name = "base-index.json.cosign.minisig" },
		"the index":         func(i *BaseIndex) { i.Files[0].Name = indexName },
		"a bad sha":         func(i *BaseIndex) { i.Files[0].SHA256 = "x" },
		"an empty file":     func(i *BaseIndex) { i.Files[0].Size = 0 },
		"too many files":    func(i *BaseIndex) { i.Files = make([]BaseFile, maxFiles+1) },
	} {
		bad := index(now)
		change(&bad)
		if _, _, err := ParseIndex(indexJSON(t, bad), now, maxSnapshotAge); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	good := string(indexJSON(t, index(now)))
	for name, data := range map[string]string{
		"an unknown field": strings.Replace(good, `{"format"`, `{"extra":1,"format"`, 1),
		"two values":       good + good,
		"not JSON":         "{",
		"over the size":    strings.Repeat(" ", maxManifest+1),
	} {
		if _, _, err := ParseIndex([]byte(data), now, maxSnapshotAge); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

// indexSubject reads the subject of an index whatever its times, so an
// expired base signed by the co-signer still counts as signed (checkBehind),
// and only of an index that's otherwise good.
func TestIndexSubject(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	old := index(now.AddDate(-1, 0, 0))
	old.Snapshot = "20251101T000000Z"
	if got := indexSubject(indexJSON(t, old)); got != old.Subject() {
		t.Errorf("an expired index's subject: %q, want %q", got, old.Subject())
	}
	old.Serial = 0
	if got := indexSubject(indexJSON(t, old)); got != "" {
		t.Errorf("an index with no serial: %q", got)
	}
}

// Versions order as publish.sh orders them, and only release.sh's forms
// parse.
func TestVersions(t *testing.T) {
	order := []string{"0.2.0-alpha.1", "0.2.0-beta.1", "0.2.0-rc.1", "0.2.0-rc.2", "0.2.0-rc.10", "0.2.0", "0.2.1", "0.10.0", "1.0.0"}
	for i, a := range order {
		va, err := parseVersion(a)
		if err != nil {
			t.Fatal(err)
		}
		for j, b := range order {
			vb, err := parseVersion(b)
			if err != nil {
				t.Fatal(err)
			}
			if got, want := va.compare(vb), cmpInt(i, j); got != want {
				t.Errorf("compare(%s, %s) = %d, want %d", a, b, got, want)
			}
		}
	}
	for _, bad := range []string{"", "v1.0.0", "1.0", "01.0.0", "1.0.0-RC.1", "1.0.0-rc", "1.0.0-rc.01", "1.0.0+x", "1234567890.0.0", "1.0.0\n"} {
		if _, err := parseVersion(bad); err == nil {
			t.Errorf("parseVersion(%q): no error", bad)
		}
	}
}

func cmpInt(a, b int) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// FuzzParseSums: no input panics, and every file it lists is a plain name
// with a SHA-256.
func FuzzParseSums(f *testing.F) {
	f.Add([]byte(sumA + "  install.sh\n"))
	f.Add([]byte(sumA + "  ../x\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		m, err := ParseSums("0.3.0", data)
		if err != nil {
			return
		}
		for name, sum := range m.Files {
			if !fileName.MatchString(name) || !hexSum.MatchString(sum) || strings.Contains(name, "/") {
				t.Fatalf("listed %q %q", name, sum)
			}
		}
	})
}

// FuzzParseIndex: no input panics, and an index it takes has a subject
// that names its own serial and expiry.
func FuzzParseIndex(f *testing.F) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	b, _ := json.Marshal(index(now))
	f.Add(b)
	f.Add([]byte(`{"format":1}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		i, m, err := ParseIndex(data, now, maxSnapshotAge)
		if err != nil {
			return
		}
		if m.Subject != i.Subject() || i.Serial == 0 || len(m.Files) != len(i.Files) {
			t.Fatalf("took %q as %+v", data, i)
		}
	})
}
