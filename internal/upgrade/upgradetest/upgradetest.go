// Package upgradetest is a fake release server for devvm upgrade's tests:
// GitHub's releases as devvm reads them, over TLS, with release keys of
// the test's own that sign each release's SHA256SUMS as minisign does.
package upgradetest

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/devvmhq/devvm/internal/minisign"
	"github.com/devvmhq/devvm/internal/minisign/minisigntest"
	"github.com/devvmhq/devvm/internal/upgrade"
)

// Signers are a fake release's signers, keys of the test's own: the three
// release keys, by role, and the old release key, which signs each
// release too while releases bridge from it to the three.
type Signers struct {
	Keys   map[minisign.Role]minisigntest.Key
	Legacy minisigntest.Key
}

// NewSigners makes the four key pairs.
func NewSigners() Signers {
	s := Signers{Keys: map[minisign.Role]minisigntest.Key{}, Legacy: minisigntest.NewKey()}
	for _, r := range minisign.Roles() {
		s.Keys[r] = minisigntest.NewKey()
	}
	return s
}

// Public is the release keys' public halves, by role, as upgrade.Source
// takes them.
func (s Signers) Public() map[minisign.Role]string {
	pub := map[minisign.Role]string{}
	for r, k := range s.Keys {
		pub[r] = k.Public()
	}
	return pub
}

// Script is a devvm that only says it's version, as a release's devvm
// --version does.
func Script(version string) []byte { return []byte("#!/bin/sh\necho " + version + "\n") }

// An Entry is a file in an archive: its contents, or for a link, its
// target.
type Entry struct {
	Body []byte
	Link string
}

// Archive returns a tar.gz of entries, by their names, in the folder top,
// as a release's archive is.
func Archive(top string, entries map[string]Entry) []byte {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	must(tw.WriteHeader(&tar.Header{Name: top + "/", Typeflag: tar.TypeDir, Mode: 0o755}))
	for name, e := range entries {
		h := &tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o755, Size: int64(len(e.Body))}
		if !strings.HasPrefix(name, "/") && !strings.HasPrefix(name, "../") {
			h.Name = top + "/" + name
		}
		if e.Link != "" {
			h.Typeflag, h.Linkname, h.Size = tar.TypeSymlink, e.Link, 0
		}
		must(tw.WriteHeader(h))
		if e.Link == "" {
			_, err := tw.Write(e.Body)
			must(err)
		}
	}
	must(tw.Close())
	must(gz.Close())
	return buf.Bytes()
}

// A Release is a fake release's files, by name.
type Release map[string][]byte

// The names of a release's signatures: the old release key's, and each
// release key's (minisign.SigName).
const (
	Sums      = "SHA256SUMS"
	LegacySig = "SHA256SUMS.minisig"
)

// NewRelease returns version's release for this platform, its archive
// holding devvm (Script's when nil) and a README, its SHA256SUMS signed
// as Signed signs it.
func NewRelease(s Signers, version string, devvm []byte) Release {
	if devvm == nil {
		devvm = Script(version)
	}
	top := upgrade.Archive(version)
	return Signed(s, version, top+".tar.gz", Archive(top, map[string]Entry{"devvm": {Body: devvm}, "README.md": {Body: []byte("devvm\n")}}))
}

// Signed returns version's release with archive as name: SHA256SUMS
// listing it, signed as a release is while releases bridge from the old
// release key: by CI's and the co-signer's keys, each with the trusted
// comment devvm-release <version>, and by the old release key, with
// devvm <version>, which 0.1 and 0.2's devvm upgrade checks.
func Signed(s Signers, version, name string, archive []byte) Release {
	sum := sha256.Sum256(archive)
	sums := []byte(hex.EncodeToString(sum[:]) + "  " + name + "\n" + strings.Repeat("0", 64) + "  devvm-" + version + ".tar.gz\n")
	return s.Sign(Release{name: archive, Sums: sums}, version)
}

// Sign signs r's SHA256SUMS as version's release, as Signed does, in
// place of r's signatures, and returns r.
func (s Signers) Sign(r Release, version string) Release {
	sums := r[Sums]
	r[LegacySig] = s.Legacy.Sign(sums, "devvm "+version)
	for _, role := range minisign.Roles() {
		delete(r, minisign.SigName(Sums, role))
	}
	for _, role := range []minisign.Role{minisign.CI, minisign.Cosign} {
		r[minisign.SigName(Sums, role)] = s.Keys[role].Sign(sums, minisign.Release.Comment(version))
	}
	return r
}

// LegacyOnly is r as 0.1 and 0.2's releases are: signed by the old
// release key alone.
func (r Release) LegacyOnly() Release {
	for _, role := range minisign.Roles() {
		delete(r, minisign.SigName(Sums, role))
	}
	return r
}

// KeysOnly is r once releases no longer bridge from the old release key:
// signed by the release keys alone.
func (r Release) KeysOnly() Release {
	delete(r, LegacySig)
	return r
}

// A Server is GitHub's releases of a repository, as devvm reads them:
// releases/latest goes to the newest's tag, releases/download/v<version>/
// has its files, and releases/latest/download/ goes to the newest's. Its
// zero Latest has no release.
type Server struct {
	*httptest.Server
	mu       sync.Mutex
	latest   string
	releases map[string]Release
	// drafts are the versions whose tags are pushed and whose releases
	// are drafts, not published yet.
	drafts map[string]bool
	// heads are the paths HEAD requests asked for, in order.
	heads []string
}

// NewServer starts a server over TLS, closed when t ends.
func NewServer(t testing.TB) *Server {
	s := Start()
	t.Cleanup(s.Close)
	return s
}

// Start starts a server over TLS, which the caller closes.
func Start() *Server {
	s := &Server{releases: map[string]Release{}, drafts: map[string]bool{}}
	s.Server = httptest.NewTLSServer(http.HandlerFunc(s.serve))
	return s
}

// Add adds version's release, the newest when latest.
func (s *Server) Add(version string, r Release, latest bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.releases[version] = r
	if latest {
		s.latest = version
	}
}

// Draft adds version as GitHub has a release whose tag is pushed while
// the release is a draft: the releases feed lists it and its tag's page
// is there, but releases/latest skips it and none of its files
// downloads, as they don't for anyone but the repository's maintainers.
func (s *Server) Draft(version string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.drafts[version] = true
}

// Heads returns the paths HEAD requests have asked for, in order, and
// forgets them.
func (s *Server) Heads() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := s.heads
	s.heads = nil
	return h
}

// Roots trusts the server's certificate alone.
func (s *Server) Roots() *x509.CertPool {
	p := x509.NewCertPool()
	p.AddCert(s.Certificate())
	return p
}

// CA is the server's certificate as PEM.
func (s *Server) CA() []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.Certificate().Raw})
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := r.URL.Path
	if r.Method == http.MethodHead {
		s.heads = append(s.heads, p)
	}
	switch {
	case p == "/releases/latest" && s.latest != "":
		http.Redirect(w, r, "/releases/tag/v"+s.latest, http.StatusFound)
	case p == "/releases.atom":
		s.feed(w)
	case strings.HasPrefix(p, "/releases/tag/v") && s.listed(strings.TrimPrefix(p, "/releases/tag/v")):
		w.WriteHeader(http.StatusOK)
	case strings.HasPrefix(p, "/releases/latest/download/") && s.latest != "":
		http.Redirect(w, r, "/releases/download/v"+s.latest+"/"+strings.TrimPrefix(p, "/releases/latest/download/"), http.StatusFound) //nolint:gosec // G710: a path on the test's own server
	case strings.HasPrefix(p, "/releases/download/v"):
		v, name, _ := strings.Cut(strings.TrimPrefix(p, "/releases/download/v"), "/")
		body, ok := s.releases[v][name]
		if !ok || s.drafts[v] {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(body)
	default:
		http.NotFound(w, r)
	}
}

// listed reports whether the feed lists version: a release's or a
// draft's.
func (s *Server) listed(version string) bool {
	return s.releases[version] != nil || s.drafts[version]
}

// feed writes the releases feed, as GitHub's releases.atom lists them:
// the feed's own link, then an entry for each release, prereleases and
// drafts too, its link the release's page.
func (s *Server) feed(w http.ResponseWriter) {
	vs := slices.Collect(maps.Keys(s.releases))
	for v := range s.drafts {
		if s.releases[v] == nil {
			vs = append(vs, v)
		}
	}
	slices.Sort(vs)
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n" +
		`<feed xmlns="http://www.w3.org/2005/Atom" xml:lang="en-US">` + "\n" +
		`  <link type="text/html" rel="alternate" href="` + s.URL + `/releases"/>` + "\n")
	for _, v := range vs {
		b.WriteString(`  <entry><id>tag:github.com,2008:Repository/1/v` + v + `</id>` +
			`<link rel="alternate" type="text/html" href="` + s.URL + `/releases/tag/v` + v + `"/>` +
			`<title>devvm ` + v + `</title></entry>` + "\n")
	}
	b.WriteString("</feed>\n")
	w.Header().Set("Content-Type", "application/atom+xml")
	_, _ = w.Write([]byte(b.String()))
}

func must(err error) {
	if err != nil {
		panic(err)
	}
}
