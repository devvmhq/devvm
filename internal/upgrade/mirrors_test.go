package upgrade_test

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/fetch"
	"github.com/devvmhq/devvm/internal/fetch/fetchtest"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/proxy"
	"github.com/devvmhq/devvm/internal/upgrade"
	"github.com/devvmhq/devvm/internal/upgrade/upgradetest"
)

// mirrored is the source at Repo, github.com's own address, through a
// proxying mirror of srv, whose certificate alone it trusts.
func mirrored(t *testing.T, srv *upgradetest.Server, s upgradetest.Signers) (upgrade.Source, *fetchtest.Mirror) {
	t.Helper()
	m := fetchtest.NewMirror(map[string]string{"/github/devvmhq/devvm": srv.URL}, srv.Roots())
	t.Cleanup(m.Close)
	n, err := fetch.NewNet(map[string]string{"github.com": m.URL + "/github"}, func(h string) string { return proxy.NormHost(h).String() })
	if err != nil {
		t.Fatal(err)
	}
	src := upgrade.NewSource(n, "", s.Public(), "")
	src.Client.Trust(m.Roots())
	return src, m
}

// Through a mirror, which follows releases/latest's redirect itself, the
// newest release is the releases feed's newest published one that isn't a
// prerelease, for devvm upgrade and the daily check alike. Each version's
// SHA256SUMS is asked for with a GET, as a HEAD for a file the mirror
// hasn't kept may be answered, and kept, as not found.
func TestMirrorLatest(t *testing.T) {
	s := upgradetest.NewSigners()
	srv := upgradetest.NewServer(t)
	for _, v := range []string{"0.1.0", "0.2.0", "0.3.0-rc.1"} {
		srv.Add(v, upgradetest.NewRelease(s, v, nil), v == "0.2.0")
	}
	srv.Draft("0.3.0")
	src, m := mirrored(t, srv, s)
	if v, err := src.Latest(t.Context()); err != nil || v != "0.2.0" {
		t.Errorf("Latest = %s, %v", v, err)
	}
	at := "GET /github/devvmhq/devvm/releases"
	want := []string{at + ".atom"}
	for _, v := range []string{"0.3.0", "0.3.0-rc.1", "0.2.0"} {
		want = append(want, at+"/download/v"+v+"/SHA256SUMS")
	}
	if got := m.Log(); !slices.Equal(got, want) {
		t.Errorf("the mirror got %q, want %q", got, want)
	}
	if v, err := src.Newest(t.Context()); err != nil || v != "0.3.0-rc.1" {
		t.Errorf("Newest = %s, %v", v, err)
	}
	path := filepath.Join(t.TempDir(), "cache", "release.json")
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	if err := src.Refresh(t.Context(), path, now, false); err != nil {
		t.Fatal(err)
	}
	if k := upgrade.ReadKnown(path); k.Latest != "0.2.0" || k.Newest != "" || !k.Checked.Equal(now) {
		t.Errorf("the daily check recorded %+v", k)
	}
	// The release it found installs, its signatures and SHA-256 checked.
	if _, err := src.Fetch(t.Context(), "0.2.0", t.TempDir()); err != nil {
		t.Errorf("Fetch: %v", err)
	}
	if got := m.Headers(); !slices.Equal(got, []string{"Accept-Encoding", "User-Agent"}) {
		t.Errorf("the mirror got the headers %q", got)
	}
}

// A mirror that only GitHub's redirect reaches, of the host its files are
// on, is asked for a version's SHA256SUMS with a GET too: it answers a HEAD
// for what it hasn't kept as not found.
func TestAssetsMirrorPublished(t *testing.T) {
	s := upgradetest.NewSigners()
	srv := upgradetest.NewServer(t)
	srv.Add("0.2.0", upgradetest.NewRelease(s, "0.2.0", nil), true)
	m := fetchtest.NewMirror(map[string]string{"/assets": srv.URL}, srv.Roots())
	t.Cleanup(m.Close)
	github := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/releases/download/") {
			http.Redirect(w, r, "https://release-assets.githubusercontent.com"+r.URL.Path, http.StatusFound) //nolint:gosec // G710: a path on the test's own mirror
			return
		}
		srv.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(github.Close)
	n, err := fetch.NewNet(map[string]string{"release-assets.githubusercontent.com": m.URL + "/assets"}, strings.ToLower)
	if err != nil {
		t.Fatal(err)
	}
	src := upgrade.NewSource(n, github.URL, s.Public(), "")
	src.Client.Trust(m.Roots())
	if v, err := src.Newest(t.Context()); err != nil || v != "0.2.0" {
		t.Errorf("Newest = %s, %v", v, err)
	}
	if got := m.Log(); !slices.Equal(got, []string{"GET /assets/releases/download/v0.2.0/SHA256SUMS"}) {
		t.Errorf("the mirror got %q", got)
	}
}

// A mirror is trusted with nothing: a release that its own keys signed,
// or an archive that isn't the signed one, is refused as from GitHub, and
// each failure names the mirror, where the request went.
func TestMirrorIsChecked(t *testing.T) {
	s := upgradetest.NewSigners()
	srv := upgradetest.NewServer(t)
	srv.Add("0.2.0", upgradetest.NewRelease(upgradetest.NewSigners(), "0.2.0", nil), true)
	changed, _ := mirrored(t, srv, s)
	if _, err := changed.Fetch(t.Context(), "0.2.0", t.TempDir()); msg.IDOf(err) != "upgrade_bad_signature" {
		t.Errorf("another's signatures: %v", err)
	}
	r := upgradetest.NewRelease(s, "0.3.0", nil)
	name := upgrade.Archive("0.3.0") + ".tar.gz"
	r[name] = append(slices.Clone(r[name]), 'x')
	srv.Add("0.3.0", r, true)
	if _, err := changed.Fetch(t.Context(), "0.3.0", t.TempDir()); msg.IDOf(err) != "upgrade_bad_checksum" {
		t.Errorf("a changed archive: %v", err)
	}

	none := upgradetest.NewServer(t)
	none.Draft("0.1.0")
	src, m := mirrored(t, none, s)
	url := m.URL + "/github/devvmhq/devvm"
	if _, err := src.Latest(t.Context()); msg.NamesOf(err) != "upgrade_no_latest url="+url {
		t.Errorf("drafts alone: %s", msg.NamesOf(err))
	}
	none.Add("0.2.0-rc.1", upgradetest.NewRelease(s, "0.2.0-rc.1", nil), false)
	m.Forget("")
	if _, err := src.Latest(t.Context()); msg.NamesOf(err) != "upgrade_no_latest url="+url {
		t.Errorf("prereleases alone: %s", msg.NamesOf(err))
	}
	f := newFixture(t, "0.1.0")
	up := f.upgrader()
	up.Source = src
	if err := up.Upgrade(t.Context(), upgrade.Options{Version: "9.9.9"}); msg.NamesOf(err) != "upgrade_not_published url="+url+" version=9.9.9" {
		t.Errorf("--to a version with no release: %s", msg.NamesOf(err))
	}
	f.unchanged()
}
