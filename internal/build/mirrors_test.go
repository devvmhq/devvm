package build

import (
	"crypto/x509"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/devvmhq/devvm/internal/baseindex"
	"github.com/devvmhq/devvm/internal/build/buildtest"
	"github.com/devvmhq/devvm/internal/fetch"
	"github.com/devvmhq/devvm/internal/fetch/fetchtest"
	"github.com/devvmhq/devvm/internal/minisign"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/proxy"
)

// mirrorGitHub puts a proxying mirror of github.com in front of srv, which
// serves devvmhq/base there, and has e reach it as [mirrors] would, with
// the mirror's CA trusted: e's BaseURL is PublishedURL, github.com's own.
func mirrorGitHub(t *testing.T, e *Env, srv *buildtest.BaseServer) *fetchtest.Mirror {
	t.Helper()
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	m := fetchtest.NewMirror(map[string]string{"/github/devvmhq/base": srv.URL}, roots)
	t.Cleanup(m.Close)
	write(t, filepath.Join(e.Dirs.TrustedCAs(), "mirror.pem"), string(m.CA()))
	n, err := fetch.NewNet(map[string]string{"github.com": m.URL + "/github"}, func(h string) string { return proxy.NormHost(h).String() })
	if err != nil {
		t.Fatal(err)
	}
	e.BaseURL, e.Net = PublishedURL, n
	return m
}

// Through a mirror that follows GitHub's redirects itself, devvm finds the
// newest base by the serial of the index the mirror has as the latest, and
// takes the index and its signatures from that serial's own release, as
// plain downloads with nothing of devvm's or the user's in them.
func TestNewestPublishedThroughMirror(t *testing.T) {
	s := newPubSetup(t)
	m := mirrorGitHub(t, s.env, s.srv)
	s.publish(s.index(pubSerial))
	p, err := PublishedBases{s.env}.Newest(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if p.Index.Serial != pubSerial || p.Root.Key != s.root {
		t.Errorf("Newest: %+v", p)
	}
	at := "GET /github/devvmhq/base/releases/"
	want := []string{at + "latest/download/" + baseindex.Name, at + "download/" + baseindex.Tag(pubSerial) + "/" + baseindex.Name}
	for _, r := range minisign.Roles() {
		want = append(want, at+"download/"+baseindex.Tag(pubSerial)+"/"+minisign.SigName(baseindex.Name, r))
	}
	if got := m.Log(); !slices.Equal(got, want) {
		t.Errorf("the mirror got %q, want %q", got, want)
	}
	// Both are net/http's own.
	if got := m.Headers(); !slices.Equal(got, []string{"Accept-Encoding", "User-Agent"}) {
		t.Errorf("the mirror got the headers %q", got)
	}
}

// A mirror whose latest lags gives the older release it has whole, its
// index and signatures its own, and once this machine accepted the newer
// one, the older is refused, never gone back to. A mirror that mixes two
// releases under one tag fails the signatures.
func TestNewestPublishedLaggingMirror(t *testing.T) {
	s := newPubSetup(t)
	m := mirrorGitHub(t, s.env, s.srv)
	s.publish(s.index(pubSerial))
	pubs := PublishedBases{s.env}
	if _, err := pubs.Newest(t.Context()); err != nil {
		t.Fatal(err)
	}
	newer := s.index(pubSerial + 100)
	s.publish(newer)
	// The mirror still has the older index as the latest.
	if p, err := pubs.Newest(t.Context()); err != nil || p.Index.Serial != pubSerial {
		t.Fatalf("a lagging mirror: serial %d, %v", p.Index.Serial, err)
	}
	m.Forget("/latest/")
	if p, err := pubs.Newest(t.Context()); err != nil || p.Index.Serial != pubSerial+100 {
		t.Fatalf("a mirror that caught up: serial %d, %v", p.Index.Serial, err)
	}
	var pe *PublishedError
	s.publish(s.index(pubSerial)) // the latest again, on another mirror say
	m.Forget("/latest/")
	if _, err := pubs.Newest(t.Context()); !errors.As(err, &pe) || pe.Reason != PublishedRefused {
		t.Errorf("an older base than this machine accepted: %v", err)
	}
	if got, err := s.accepted(); err != nil || got.Serial != pubSerial+100 {
		t.Errorf("published.json: %+v, %v", got, err)
	}

	s = newPubSetup(t)
	m = mirrorGitHub(t, s.env, s.srv)
	old := s.index(pubSerial)
	data := s.encode(old)
	other := s.index(pubSerial + 100)
	s.serve(baseindex.Tag(pubSerial), data, s.keys.Sign(s.encode(other), other.Subject(), minisign.CI, minisign.Cosign))
	if _, err := (PublishedBases{s.env}).Newest(t.Context()); !errors.As(err, &pe) || pe.Reason != PublishedRefused {
		t.Errorf("one release's index with another's signatures: %v", err)
	}
	if len(m.Log()) == 0 {
		t.Error("the mirror got nothing")
	}
}

// A mirror that says the index isn't there, the latest or a release's own,
// stops devvm with the mirror's address: it's no word that no base is
// published. One that answers with something else, such as a sign-in page,
// or not at all, falls back as GitHub itself would.
func TestPublishedMirrorLacks(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(s *pubSetup)
		want PublishedReason
		url  string // what the message names, below the mirror
	}{
		{"nothing at the latest", func(*pubSetup) {}, PublishedUnmirrored, "latest/download/" + baseindex.Name},
		{"nothing at the tag", func(s *pubSetup) {
			s.serve("v9", s.encode(s.index(pubSerial)), nil) // the latest, but not at its serial's tag
		}, PublishedUnmirrored, "download/" + baseindex.Tag(pubSerial) + "/" + baseindex.Name},
		{"no signature", func(s *pubSetup) {
			s.serve(baseindex.Tag(pubSerial), s.encode(s.index(pubSerial)), nil)
		}, PublishedUnmirrored, "download/" + baseindex.Tag(pubSerial) + "/" + minisign.SigName(baseindex.Name, minisign.Roles()[0])},
		{"a sign-in page", func(s *pubSetup) { s.serve("v9", []byte("<!doctype html><title>Sign in</title>"), nil) }, PublishedRefused, "latest/download/" + baseindex.Name},
		{"no serial", func(s *pubSetup) { s.serve("v9", []byte(`{"format":1}`), nil) }, PublishedRefused, "latest/download/" + baseindex.Name},
		{"a serial that's a path", func(s *pubSetup) { s.serve("v9", []byte(`{"serial":"../../x"}`), nil) }, PublishedRefused, "latest/download/" + baseindex.Name},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newPubSetup(t)
			m := mirrorGitHub(t, s.env, s.srv)
			tc.edit(s)
			_, err := PublishedBases{s.env}.Newest(t.Context())
			pe, ok := errors.AsType[*PublishedError](err)
			at := m.URL + "/github/devvmhq/base/releases/" + tc.url
			if !ok || pe.Reason != tc.want || !strings.Contains(err.Error(), at) || errors.Is(err, ErrUnpublished) {
				t.Fatalf("Newest: %v, want reason %d naming %s", err, tc.want, at)
			}
			if tc.want == PublishedUnmirrored && msg.NamesOf(err) != "base_mirror_lacks url="+at {
				t.Errorf("names %s", msg.NamesOf(err))
			}
		})
	}
	t.Run("the mirror gone", func(t *testing.T) {
		s := newPubSetup(t)
		mirrorGitHub(t, s.env, s.srv).Close()
		_, err := PublishedBases{s.env}.Newest(t.Context())
		if pe, ok := errors.AsType[*PublishedError](err); !ok || pe.Reason != PublishedUnreachable {
			t.Errorf("Newest: %v, want it unreachable", err)
		}
	})
}

// A mirror that only GitHub's redirect reaches, of the host its files are
// on, is a mirror all the same: without the index, it stops devvm, named by
// the address that answered, with no signature GitHub put in it.
func TestPublishedAssetsMirrorLacks(t *testing.T) {
	s := newPubSetup(t)
	assets := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(assets.Close)
	github := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://release-assets.githubusercontent.com"+r.URL.Path+"?sig=signed", http.StatusFound) //nolint:gosec // G710: a path on the test's own mirror
	}))
	t.Cleanup(github.Close)
	n, err := fetch.NewNet(map[string]string{"release-assets.githubusercontent.com": assets.URL + "/assets"}, strings.ToLower)
	if err != nil {
		t.Fatal(err)
	}
	s.env.BaseURL, s.env.Net = github.URL, n
	_, err = PublishedBases{s.env}.Newest(t.Context())
	want := "base_mirror_lacks url=" + assets.URL + "/assets/releases/latest/download/" + baseindex.Name
	if pe, ok := errors.AsType[*PublishedError](err); !ok || pe.Reason != PublishedUnmirrored || msg.NamesOf(err) != want {
		t.Errorf("Newest: %v, want %s", err, want)
	}

	// GitHub itself without one signature and the mirror without a later
	// one: the mirror is named.
	data, i := s.encode(s.index(pubSerial)), s.index(pubSerial)
	files := s.keys.Sign(data, i.Subject(), minisign.Recovery)
	files[baseindex.Name] = data
	s.srv.Publish(baseindex.Tag(pubSerial), files)
	roots := x509.NewCertPool()
	roots.AddCert(s.srv.Certificate())
	m := fetchtest.NewMirror(map[string]string{"/assets": s.srv.URL}, roots)
	t.Cleanup(m.Close)
	first, later := minisign.SigName(baseindex.Name, minisign.CI), minisign.SigName(baseindex.Name, minisign.Cosign)
	mixed := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/"+first) {
			http.NotFound(w, r)
			return
		}
		http.Redirect(w, r, "https://release-assets.githubusercontent.com"+r.URL.Path, http.StatusFound) //nolint:gosec // G710: a path on the test's own mirror
	}))
	t.Cleanup(mixed.Close)
	if n, err = fetch.NewNet(map[string]string{"release-assets.githubusercontent.com": m.URL + "/assets"}, strings.ToLower); err != nil {
		t.Fatal(err)
	}
	s.env.BaseURL, s.env.Net = mixed.URL, n
	_, err = PublishedBases{s.env}.Newest(t.Context())
	want = "base_mirror_lacks url=" + m.URL + "/assets/releases/download/" + baseindex.Tag(pubSerial) + "/" + later
	if msg.NamesOf(err) != want {
		t.Errorf("a signature GitHub lacks, then one the mirror does: %v, want %s", err, want)
	}

	// The mirror answers with a page, such as a sign-in's: it's named, not
	// GitHub, which only sent the request on.
	page := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("<!doctype html>")) }))
	t.Cleanup(page.Close)
	if n, err = fetch.NewNet(map[string]string{"release-assets.githubusercontent.com": page.URL + "/assets"}, strings.ToLower); err != nil {
		t.Fatal(err)
	}
	s.env.BaseURL, s.env.Net = github.URL, n
	_, err = PublishedBases{s.env}.Newest(t.Context())
	if pe, ok := errors.AsType[*PublishedError](err); !ok || pe.Reason != PublishedRefused || !strings.Contains(err.Error(), page.URL+"/assets/releases/latest/download/"+baseindex.Name+": ") {
		t.Errorf("a page in the index's place: %v, want it refused and the mirror named", err)
	}
}

// Base downloads through a mirror, each of its files checked as ever: one
// the mirror changed is refused, and base is built here. A mirror without
// the index fails the build rather than have base built here unasked, for
// a kernel too.
func TestDownloadThroughMirror(t *testing.T) {
	d := newDLTest(t)
	m := mirrorGitHub(t, d.b, d.srv)
	d.publish(t, d.root, nil)
	if err := d.build(t); err != nil {
		t.Fatal(err)
	}
	if key, built := d.imported(); key == "" || built {
		t.Errorf("imported %q, built %v", key, built)
	}
	if got := m.Headers(); !slices.Equal(got, []string{"Accept-Encoding", "User-Agent"}) {
		t.Errorf("the mirror got the headers %q", got)
	}

	d = newDLTest(t)
	mirrorGitHub(t, d.b, d.srv)
	p := d.publish(t, d.root, nil)
	files := d.keys.Release(d.s.Index(dlSerial, dlExpires, p), []buildtest.Publication{p})
	name := baseindex.FileName(baseindex.RoleBase, d.root, d.s.Arch)
	files[name] = append(files[name][:len(files[name])-1:len(files[name])-1], 'x')
	d.srv.Publish(baseindex.Tag(dlSerial), files)
	if err := d.build(t); err != nil {
		t.Fatal(err)
	}
	if key, built := d.imported(); key != "" || !built {
		t.Errorf("a changed file: imported %q, built %v", key, built)
	}
	if !slices.ContainsFunc(d.said.Names(), func(s string) bool { return strings.HasPrefix(s, "base_download_refused why=a file its index lists") }) {
		t.Errorf("a changed file: said %q", d.said.Names())
	}

	// The index and its signatures there, but not the root's file, as from
	// a mirror that takes no large files.
	d = newDLTest(t)
	m = mirrorGitHub(t, d.b, d.srv)
	p = d.publish(t, d.root, nil)
	files = d.keys.Release(d.s.Index(dlSerial, dlExpires, p), []buildtest.Publication{p})
	name = baseindex.FileName(baseindex.RoleBase, d.root, d.s.Arch)
	delete(files, name)
	d.srv.Publish(baseindex.Tag(dlSerial), files)
	want := "base_mirror_lacks url=" + m.URL + "/github/devvmhq/base/releases/download/" + baseindex.Tag(dlSerial) + "/" + name
	if err := d.build(t); msg.NamesOf(err) != want {
		t.Errorf("a mirror without the root: %v, want %s", err, want)
	}
	if key, built := d.imported(); key != "" || built {
		t.Errorf("a mirror without the root: imported %q, built %v", key, built)
	}

	d = newDLTest(t)
	mirrorGitHub(t, d.b, d.srv)
	if err := d.build(t); msg.IDOf(err) != "base_mirror_lacks" {
		t.Errorf("a mirror without the index: %v", err)
	}
	if key, built := d.imported(); key != "" || built {
		t.Errorf("a mirror without the index: imported %q, built %v", key, built)
	}
	pk := PublishedKernels{Builds{d.b}}
	_, wanted, err := pk.Newest(t.Context())
	if !wanted || msg.IDOf(pk.SayFallback(t.Context(), err)) != "base_mirror_lacks" {
		t.Errorf("a kernel: %v, %v", wanted, err)
	}
}

// The Env that devvm-basebuild has no mirrors in reaches GitHub itself,
// and Ubuntu's archive is read through the Env's Net, the lists' client
// too.
func TestFinderTakesNet(t *testing.T) {
	n, err := fetch.NewNet(map[string]string{"snapshot.ubuntu.com": "https://mirror.example/snap", "ports.ubuntu.com": "http://mirror.example/ports"}, strings.ToLower)
	if err != nil {
		t.Fatal(err)
	}
	e := &Env{Dirs: paths.Dirs{Config: t.TempDir()}, Net: n}
	f, err := Archive{e}.finder()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []*fetch.Client{f.Client, f.Lists} {
		for in, want := range map[string]string{
			"https://snapshot.ubuntu.com/ubuntu/x":   "https://mirror.example/snap/ubuntu/x",
			"http://ports.ubuntu.com/ubuntu-ports/x": "http://mirror.example/ports/ubuntu-ports/x",
		} {
			if at, _ := c.At(in); at != want {
				t.Errorf("%s goes to %s, want %s", in, at, want)
			}
		}
	}
}
