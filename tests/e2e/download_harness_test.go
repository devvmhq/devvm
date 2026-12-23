//go:build e2e

package e2e

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/devvmhq/devvm/internal/fetch"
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
			f := &ubuntu.Finder{Arch: "arm64", Assets: assets, Client: ubuntu.NewClient(fetch.Net{}), Now: func() time.Time { return now }}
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

// A build that failed at the unreachable snapshot service names each
// package of the recorded set it couldn't download though devvm's cache
// holds it, by the pool file its entry names, and nothing else.
func TestHarnessNotTaken(t *testing.T) {
	fetch := func(path string) string {
		return "E: Failed to fetch http://127.0.0.1:9/20261217T160000Z/" + path + "  Unable to connect to 127.0.0.1:9:"
	}
	pkg := func(name, version, filename string) state.Package {
		p := stalePkg(name, version)
		p.Entry += "Filename: " + filename + "\n"
		return p
	}
	const (
		perlFile  = "pool/main/p/perl/perl-base_5.40.1-7ubuntu0.6_arm64.deb"
		shadow    = "pool/main/s/shadow/passwd_4.17.4-2ubuntu3.2_arm64.deb"
		libstdcxx = "pool/main/g/gcc-15/libstdc++6_15.2.0-4ubuntu1_arm64.deb"
	)
	set := []state.Package{
		pkg("perl-base", "5.40.1-7ubuntu0.6", perlFile),
		// An epoch is in the version, never in the pool's file name.
		pkg("passwd", "1:4.17.4-2ubuntu3.2", shadow),
		pkg("libstdc++6", "15.2.0-4ubuntu1", libstdcxx),
	}
	const one = " is in devvm's package cache, and the build didn't take it from there"
	for _, tc := range []struct{ name, text, uncached, want string }{
		{name: "no failed download", text: "E: Unable to locate package nope"},
		{name: "one, said twice", text: fetch(perlFile) + "\n" + fetch(perlFile), want: "perl-base 5.40.1-7ubuntu0.6 (arm64)" + one},
		{name: "an epoch", text: fetch(shadow), want: "passwd 1:4.17.4-2ubuntu3.2 (arm64)" + one},
		{name: "a name apt escapes", text: fetch(strings.ReplaceAll(libstdcxx, "+", "%2b")), want: "libstdc++6 15.2.0-4ubuntu1 (arm64)" + one},
		{
			name: "two", text: fetch(perlFile) + "\n" + fetch(shadow),
			want: "perl-base 5.40.1-7ubuntu0.6 (arm64), passwd 1:4.17.4-2ubuntu3.2 (arm64) are in devvm's package cache, and the build didn't take them from there",
		},
		{
			name: "through the pin's list",
			text: "E: Failed to fetch mirror+file:/var/cache/devvm/packages/pin.mirrors/" + perlFile + "  404  Not Found [IP: 1.2.3.4 80]",
			want: "perl-base 5.40.1-7ubuntu0.6 (arm64)" + one,
		},
		{name: "one the cache lacks", text: fetch(perlFile), uncached: "perl-base"},
		{name: "one the set doesn't hold", text: fetch("pool/main/p/perl/perl-base_5.40.1-7ubuntu0.7_arm64.deb")},
		{name: "a list", text: fetch("dists/resolute-updates/InRelease")},
		{name: "another server's", text: "E: Failed to fetch http://ports.ubuntu.com/ubuntu-ports/" + perlFile + "  404"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := notTaken(tc.text, set, func(p state.Package) bool { return p.Name != tc.uncached }); got != tc.want {
				t.Errorf("notTaken = %q, want %q", got, tc.want)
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
	// Through the pin's list, every place apt could reach failed.
	pinned := "E: Failed to fetch mirror+file:/var/cache/devvm/packages/pin.mirrors/pool/main/a/apt/apt.deb  404  Not Found [IP: 1.2.3.4 80]"
	if got := snapshotFetches("Get:1 copy:/mnt/devvm-packages ./ apt 3.2\n" + pinned); got != pinned {
		t.Errorf("snapshotFetches = %q, want %q", got, pinned)
	}
}

// A pinned build with the snapshot service unreachable takes the packages
// an earlier build recorded from devvm's cache, and says which came from
// elsewhere; one that took none from the cache, or one from the
// unreachable service, fails the check, and a replay has nothing to check.
func TestHarnessCameFrom(t *testing.T) {
	const cache = "Get:1 copy:/mnt/devvm-packages ./ perl-base 5.40.1-7ubuntu0.6 [1851 kB]\n"
	const pool = "devvm: tar 1.35 came from http://ports.ubuntu.com/ubuntu-ports\n"
	for name, c := range map[string]struct {
		text, note string
		bad        bool
	}{
		"from the cache":          {text: cache + cache, note: "2 packages came from devvm's package cache"},
		"from the cache and pool": {text: cache + pool, note: "1 packages came from devvm's package cache, and tar 1.35 came from http://ports.ubuntu.com/ubuntu-ports"},
		"none from the cache":     {text: pool, bad: true},
		"from the snapshot":       {text: cache + "devvm: tar 1.35 came from http://127.0.0.1:9/20261222T000000Z\n", bad: true},
		"a replay":                {text: "Get:1" + replayed + "./ InRelease\n", note: "it replayed the packages its key recorded"},
		"a line that isn't apt's": {text: cache + "  Get:2 copy:/mnt/devvm-packages ./ x 1\n", note: "1 packages came from devvm's package cache"},
	} {
		note, err := cameFrom(c.text)
		if (err != nil) != c.bad || !c.bad && note != c.note {
			t.Errorf("%s: %q, %v", name, note, err)
		}
	}
}
