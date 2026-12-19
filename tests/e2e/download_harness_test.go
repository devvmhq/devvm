//go:build e2e

package e2e

import (
	"archive/tar"
	"bytes"
	"cmp"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/ubuntu"
	"github.com/devvmhq/devvm/internal/ubuntu/ubuntutest"
)

// The download section's own logic, which needs no VM.

// stalePkg is a package of a list: its entry, and as a record's set has
// it, its SHA-256 made from its name and version.
func stalePkg(name, version string) state.Package {
	sum := sha256.Sum256([]byte(name + " " + version))
	p := state.Package{Name: name, Version: version, Arch: "arm64", SHA256: hex.EncodeToString(sum[:]), Size: 1}
	p.Entry = "Package: " + p.Name + "\nVersion: " + p.Version + "\nArchitecture: " + p.Arch + "\nSHA256: " + p.SHA256 + "\n"
	return p
}

// staleList is a package list of pkgs.
func staleList(pkgs ...state.Package) []byte {
	var b strings.Builder
	for _, p := range pkgs {
		b.WriteString(p.Entry + "\n")
	}
	return []byte(b.String())
}

// staleTar is a tar in gzip of files, by name, in the order of names.
func staleTar(t *testing.T, names []string, files map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	for _, n := range names {
		if err := tw.WriteHeader(&tar.Header{Name: n, Mode: 0o644, Size: int64(len(files[n])), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(files[n]); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// serveFiles serves files, by their paths, for the test, and returns the
// server's address; any other path is a 404.
func serveFiles(t *testing.T, files map[string][]byte) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, ok := files[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(b)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// gzipped is b in gzip.
func gzipped(t *testing.T, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// The cached base is stale exactly when the live archive's -updates or
// -security no longer lists a package of its record that the snapshot's
// lists of those pockets named; a package of the release pocket, which
// the live lists read here never name, stays. A record it can't read is
// stale too, and a live archive it can't read fails the check.
func TestHarnessDownloadStaleRecord(t *testing.T) {
	const list = "main/binary-arm64/Packages"
	key := ubuntutest.NewKey()
	assets := fstest.MapFS{ubuntu.ArchiveKeyring: {Data: key.Keyring}}
	now := time.Now().UTC()
	at := now.Add(-48 * time.Hour)
	release, updates, security := ubuntu.Series, ubuntu.Series+"-updates", ubuntu.Series+"-security"

	bash, apt := stalePkg("bash", "5.3-1"), stalePkg("apt", "3.2.2")
	passwd, passwdNew := stalePkg("passwd", "1:4.17.4-2ubuntu3.1"), stalePkg("passwd", "1:4.17.4-2ubuntu3.2")
	curl := stalePkg("curl", "8.14-1ubuntu1")
	snap := map[string][]byte{
		release:  staleList(bash, stalePkg("passwd", "1:4.17.4-2ubuntu3")),
		updates:  staleList(apt, passwd),
		security: staleList(curl),
	}
	dir := t.TempDir()
	// writeRecord writes a record named name of suites' InRelease files and
	// lists, as lists has them (snap's when nil), any extra files, and
	// setJSON as its packages.json.
	writeRecord := func(name string, suites []string, lists map[string][]byte, setJSON []byte, extra map[string][]byte) string {
		if lists == nil {
			lists = snap
		}
		files := map[string][]byte{"packages.json": setJSON}
		names := []string{}
		for i, suite := range suites {
			n := string(rune('1' + i))
			files[n+".InRelease"] = key.InRelease(suite, at, map[string][]byte{list: lists[suite]})
			files[n+"0.Packages"] = lists[suite]
			names = append(names, n+".InRelease", n+"0.Packages")
		}
		for n, b := range extra {
			files[n] = b
			names = append(names, n)
		}
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, staleTar(t, append(names, "packages.json"), files), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	setOf := func(pkgs ...state.Package) []byte {
		b, err := json.Marshal(state.PackageSet{Packages: pkgs})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	all := []string{release, updates, security}
	setJSON := setOf(bash, apt, passwd, curl)
	record := writeRecord("record.tar.gz", all, nil, setJSON, nil)
	noEntry := apt
	noEntry.Entry = ""
	moved := []state.Package{apt, passwd}
	sec := []state.Package{curl}
	const cant = "its record can't be read: "

	for _, tc := range []struct {
		name              string
		updates, security []state.Package
		record            string
		edit              func(served map[string][]byte) // the live archive, changed
		want, wantErr     string
	}{
		{name: "nothing has moved", updates: moved, security: sec},
		{name: "a newer version beside the old", updates: []state.Package{apt, passwd, passwdNew}, security: sec},
		{
			name: "an updates package replaced", updates: []state.Package{apt, passwdNew}, security: sec,
			want: "Ubuntu's archive no longer lists passwd 1:4.17.4-2ubuntu3.1 (arm64)",
		},
		{
			name: "a security package replaced", updates: moved,
			want: "Ubuntu's archive no longer lists curl 8.14-1ubuntu1 (arm64)",
		},
		{name: "a package moved between the pockets", updates: []state.Package{apt}, security: []state.Package{curl, passwd}},
		{
			name: "a list no InRelease names", want: cant + "a package list that no InRelease of the record names",
			record: writeRecord("unnamed.tar.gz", all, nil, setJSON, map[string][]byte{"40.Packages": staleList(passwdNew)}),
		},
		{name: "a record that isn't there", record: filepath.Join(dir, "none"), want: cant + "open "},
		{
			name: "a record of the release pocket alone", want: cant + "the record has no InRelease of " + updates,
			record: writeRecord("release.tar.gz", all[:1], nil, setJSON, nil),
		},
		{
			name: "a record without security's InRelease", want: cant + "the record has no InRelease of " + security,
			record: writeRecord("nosec.tar.gz", all[:2], nil, setJSON, nil),
		},
		{
			name: "a record whose changing pockets list nothing", want: cant + "the record's lists of -updates and -security name no package",
			record: writeRecord("empty.tar.gz", all, map[string][]byte{release: snap[release]}, setJSON, nil),
		},
		{
			name: "a record of no packages", want: cant + "the record names no package",
			record: writeRecord("noset.tar.gz", all, nil, setOf(), nil),
		},
		{
			name: "a record with a package not whole", want: cant + "the record names no package, or one without",
			record: writeRecord("partset.tar.gz", all, nil, setOf(bash, noEntry), nil),
		},
		{
			name: "the archive's security unreachable", updates: moved, security: sec, wantErr: "404",
			edit: func(s map[string][]byte) { delete(s, "/dists/"+security+"/InRelease") },
		},
		{
			name: "a live list that isn't its InRelease's", updates: moved, security: sec, wantErr: "isn't the list its InRelease names",
			edit: func(s map[string][]byte) { s["/dists/"+updates+"/"+list+".gz"] = gzipped(t, staleList(apt)) },
		},
		{
			name: "another pocket's InRelease", updates: moved, security: sec, wantErr: "InRelease is " + updates + "'s",
			edit: func(s map[string][]byte) { s["/dists/"+security+"/InRelease"] = s["/dists/"+updates+"/InRelease"] },
		},
		{
			name: "a live InRelease over a week old", updates: moved, security: sec, wantErr: "over a week ago",
			edit: func(s map[string][]byte) {
				s["/dists/"+updates+"/InRelease"] = key.InRelease(updates, now.Add(-8*24*time.Hour), map[string][]byte{list: staleList(moved...)})
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			served := map[string][]byte{}
			for suite, pkgs := range map[string][]state.Package{updates: tc.updates, security: tc.security} {
				l := staleList(pkgs...)
				gz := gzipped(t, l)
				// Another architecture's list and an empty one, which the
				// server doesn't have: neither is read.
				served["/dists/"+suite+"/InRelease"] = key.InRelease(suite, now.Add(-time.Hour), map[string][]byte{
					list: l, list + ".gz": gz, "main/binary-amd64/Packages": staleList(bash), "universe/binary-arm64/Packages": nil,
				})
				served["/dists/"+suite+"/"+list+".gz"] = gz
			}
			if tc.edit != nil {
				tc.edit(served)
			}
			url := serveFiles(t, served)
			rec := record
			if tc.record != "" {
				rec = tc.record
			}
			f := &ubuntu.Finder{Arch: "arm64", Assets: assets, Client: ubuntu.NewClient(), Now: func() time.Time { return now }}
			got, err := staleRecord(t.Context(), f, rec, url)
			switch {
			case tc.wantErr != "":
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want one with %q", err, tc.wantErr)
				}
			case err != nil:
				t.Fatal(err)
			case tc.want == "" && got != "", tc.want != "" && !strings.HasPrefix(got, tc.want):
				t.Fatalf("stale = %q, want %q", got, tc.want)
			}
		})
	}
}

// A build at a snapshot with the snapshot service unreachable can't get
// its packages exactly when the live archive's -updates or -security no
// longer lists one of them that the snapshot's lists of those pockets
// named, read from devvm's own copies of the snapshot's files; a package
// of the release pocket stays. Copies that aren't what the snapshot's
// record names fail the check.
func TestHarnessStaleSnapshot(t *testing.T) {
	const list = "main/binary-arm64/Packages"
	const at = "20261216T200000Z"
	key := ubuntutest.NewKey()
	assets := fstest.MapFS{ubuntu.ArchiveKeyring: {Data: key.Keyring}}
	now := time.Now().UTC()
	release, updates, security := ubuntu.Series, ubuntu.Series+"-updates", ubuntu.Series+"-security"
	bash, apt := stalePkg("bash", "5.3-1"), stalePkg("apt", "3.2.2")
	perl, perlNew := stalePkg("perl-base", "5.40.1-7ubuntu0.6"), stalePkg("perl-base", "5.40.1-7ubuntu0.7")
	snap := map[string][]byte{release: staleList(bash), updates: staleList(apt, perl), security: staleList(perl)}
	set := []state.Package{bash, apt, perl}
	sumOf := func(b []byte) string {
		s := sha256.Sum256(b)
		return hex.EncodeToString(s[:])
	}
	// copies writes devvm's copies of the snapshot in a new images folder:
	// its record and each file in gzip under the SHA-256 of the file, as
	// edit leaves them.
	copies := func(edit func(pin *state.SnapshotPin, files map[string][]byte)) string {
		images := t.TempDir()
		dir := filepath.Join(images, "snapshots")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		pin := state.SnapshotPin{Time: at, InRelease: map[string]string{}}
		files := map[string][]byte{}
		for suite, l := range snap {
			rel := key.InRelease(suite, now.Add(-48*time.Hour), map[string][]byte{list: l})
			pin.InRelease[suite] = sumOf(rel)
			files[sumOf(rel)], files[sumOf(l)] = rel, l
		}
		if edit != nil {
			edit(&pin, files)
		}
		for sum, b := range files {
			if err := os.WriteFile(filepath.Join(dir, sum+".gz"), gzipped(t, b), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		b, err := json.Marshal(pin)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, at+".json"), b, 0o600); err != nil {
			t.Fatal(err)
		}
		return images
	}
	moved, sec := []state.Package{apt, perl}, []state.Package{perl}

	for _, tc := range []struct {
		name              string
		updates, security []state.Package
		edit              func(pin *state.SnapshotPin, files map[string][]byte)
		at                string
		want, wantErr     string
	}{
		{name: "nothing has moved", updates: moved, security: sec},
		{name: "a newer version beside the old", updates: []state.Package{apt, perl, perlNew}, security: sec},
		{name: "replaced in one pocket, listed in the other", updates: []state.Package{apt, perlNew}, security: sec},
		{
			name: "replaced in both pockets", updates: []state.Package{apt, perlNew}, security: []state.Package{perlNew},
			want: "Ubuntu's archive no longer lists perl-base 5.40.1-7ubuntu0.6 (arm64)",
		},
		{name: "no copies of the snapshot", updates: moved, security: sec, at: "20261101T000000Z", wantErr: "devvm's copies of the snapshot 20261101T000000Z: open "},
		{
			name: "a copy that isn't its InRelease", updates: moved, security: sec, wantErr: "the copy of " + updates + "'s InRelease isn't the file of its SHA-256",
			edit: func(pin *state.SnapshotPin, files map[string][]byte) {
				files[pin.InRelease[updates]] = []byte("another file")
			},
		},
		{
			name: "a copy that isn't its list", updates: moved, security: sec, wantErr: "the copy of " + security + "/" + list + " isn't the list its InRelease names",
			edit: func(_ *state.SnapshotPin, files map[string][]byte) { files[sumOf(snap[security])] = staleList(apt) },
		},
		{
			name: "a record without security's InRelease", updates: moved, security: sec, wantErr: "the record has no InRelease of " + security,
			edit: func(pin *state.SnapshotPin, _ map[string][]byte) { delete(pin.InRelease, security) },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			served := map[string][]byte{}
			for suite, pkgs := range map[string][]state.Package{updates: tc.updates, security: tc.security} {
				l := staleList(pkgs...)
				gz := gzipped(t, l)
				served["/dists/"+suite+"/InRelease"] = key.InRelease(suite, now.Add(-time.Hour), map[string][]byte{list: l, list + ".gz": gz})
				served["/dists/"+suite+"/"+list+".gz"] = gz
			}
			f := &ubuntu.Finder{Arch: "arm64", Assets: assets, Client: ubuntu.NewClient(), Now: func() time.Time { return now }}
			got, err := staleSnapshot(t.Context(), f, copies(tc.edit), cmp.Or(tc.at, at), set, serveFiles(t, served))
			switch {
			case tc.wantErr != "":
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want one with %q", err, tc.wantErr)
				}
			case err != nil:
				t.Fatal(err)
			case got != tc.want:
				t.Fatalf("stale = %q, want %q", got, tc.want)
			}
		})
	}
}

// A build at the unreachable snapshot service is blamed on the archive
// only when every package whose download from it failed is one the
// recorded set holds at that version and the archive no longer lists,
// and none is in devvm's package cache, which fails it.
func TestHarnessDroppedFrom(t *testing.T) {
	// fetch is apt's line for a download from the unreachable snapshot
	// service: the pool path its lists' Filename names.
	fetch := func(path string) string {
		return "E: Failed to fetch http://127.0.0.1:9/20261217T160000Z/" + path + "  Unable to connect to 127.0.0.1:9:"
	}
	pkg := func(name, version, filename string) state.Package {
		p := stalePkg(name, version)
		p.Entry += "Filename: " + filename + "\n"
		return p
	}
	perl := pkg("perl-base", "5.40.1-7ubuntu0.6", "pool/main/p/perl/perl-base_5.40.1-7ubuntu0.6_arm64.deb")
	libperl := pkg("libperl5.40", "5.40.1-7ubuntu0.6", "pool/main/p/perl/libperl5.40_5.40.1-7ubuntu0.6_arm64.deb")
	// An epoch is in the version, never in the pool's file name.
	passwd := pkg("passwd", "1:4.17.4-2ubuntu3.2", "pool/main/s/shadow/passwd_4.17.4-2ubuntu3.2_arm64.deb")
	libstdcxx := pkg("libstdc++6", "15.2.0-4ubuntu1", "pool/main/g/gcc-15/libstdc++6_15.2.0-4ubuntu1_arm64.deb")
	set := []state.Package{perl, libperl, passwd, libstdcxx}
	goneAll := func(failed []state.Package) ([]state.Package, error) { return failed, nil }
	goneBut := func(name string) func([]state.Package) ([]state.Package, error) {
		return func(failed []state.Package) ([]state.Package, error) {
			var gone []state.Package
			for _, p := range failed {
				if p.Name != name {
					gone = append(gone, p)
				}
			}
			return gone, nil
		}
	}
	both := fetch("pool/main/p/perl/perl-base_5.40.1-7ubuntu0.6_arm64.deb") + "\n" + fetch("pool/main/p/perl/libperl5.40_5.40.1-7ubuntu0.6_arm64.deb")
	list := "W: Failed to fetch http://127.0.0.1:9/20261217T160000Z/dists/resolute-updates/InRelease  Unable to connect to 127.0.0.1:9:"
	const cacheless = ", and devvm's package cache doesn't hold it"
	for _, tc := range []struct {
		name, text string
		gone       func([]state.Package) ([]state.Package, error)
		cached     []string
		want       string
		wantErr    string
	}{
		{name: "no failed download", text: "E: Unable to locate package nope", gone: goneAll},
		{
			name: "every failed one gone", gone: goneAll, text: both + "\n" + both,
			want: "Ubuntu's archive no longer lists perl-base 5.40.1-7ubuntu0.6 (arm64), libperl5.40 5.40.1-7ubuntu0.6 (arm64), and devvm's package cache doesn't hold them",
		},
		{name: "an epoch", gone: goneAll, text: fetch("pool/main/s/shadow/passwd_4.17.4-2ubuntu3.2_arm64.deb"), want: "Ubuntu's archive no longer lists passwd 1:4.17.4-2ubuntu3.2 (arm64)" + cacheless},
		{name: "a name apt escapes", gone: goneAll, text: fetch("pool/main/g/gcc-15/libstdc%2b%2b6_15.2.0-4ubuntu1_arm64.deb"), want: "Ubuntu's archive no longer lists libstdc++6 15.2.0-4ubuntu1 (arm64)" + cacheless},
		{
			name: "one devvm's cache holds", gone: goneAll, text: both, cached: []string{"libperl5.40"},
			wantErr: "Ubuntu's archive no longer lists libperl5.40 5.40.1-7ubuntu0.6 (arm64), which devvm's package cache holds, and the build didn't take it from there",
		},
		{
			name: "two devvm's cache holds", gone: goneAll, text: both, cached: []string{"perl-base", "libperl5.40"},
			wantErr: "Ubuntu's archive no longer lists perl-base 5.40.1-7ubuntu0.6 (arm64), libperl5.40 5.40.1-7ubuntu0.6 (arm64), which devvm's package cache holds, and the build didn't take them from there",
		},
		{name: "one the archive still lists", gone: goneBut("libperl5.40"), text: both},
		{name: "one the set doesn't hold", gone: goneAll, text: fetch("pool/main/p/perl/perl-base_5.40.1-7ubuntu0.7_arm64.deb")},
		{name: "a list alone", gone: goneAll, text: list},
		{name: "a list beside a dropped package", gone: goneAll, text: both + "\n" + list},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := droppedFrom(tc.text, set, tc.gone, func(p state.Package) bool { return slices.Contains(tc.cached, p.Name) })
			switch {
			case tc.wantErr != "":
				if err == nil || err.Error() != tc.wantErr || got != "" {
					t.Errorf("droppedFrom = %q, %v; want the error %q", got, err, tc.wantErr)
				}
			case err != nil || got != tc.want:
				t.Errorf("droppedFrom = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

// The check at the snapshot finds apt's lines for a package it failed to
// download from the unreachable snapshot service, and no other line.
func TestHarnessDownloadSnapshotFetches(t *testing.T) {
	gone := "E: Failed to fetch http://127.0.0.1:9/ubuntu/20261216T200000Z/pool/main/s/shadow/passwd_4.17.4-2ubuntu3.1_arm64.deb  " +
		"Could not connect to 127.0.0.1:9 (127.0.0.1). - connect (111: Connection refused)"
	log := strings.Join([]string{
		"+ limactl shell devvm-build sudo bash -s -- sources http://127.0.0.1:9/ubuntu/20261216T200000Z",
		"Get:1 http://ports.ubuntu.com/ubuntu-ports resolute-updates/main arm64 Packages [5790 kB]",
		gone,
		"E: Unable to fetch some archives, maybe run apt-get update or try with --fix-missing?",
	}, "\n")
	if got := snapshotFetches(log); got != gone {
		t.Errorf("snapshotFetches = %q, want %q", got, gone)
	}
	if got := snapshotFetches("E: Failed to fetch http://ports.ubuntu.com/ubuntu-ports/pool/main/a/apt/apt.deb  404"); got != "" {
		t.Errorf("another server's failure: %q", got)
	}
}
