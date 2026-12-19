package ubuntu

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/devvmhq/devvm/assets"
	"github.com/devvmhq/devvm/internal/fetch"
	"github.com/devvmhq/devvm/internal/ubuntu/ubuntutest"
)

// Ubuntu's listing, its checksums and a snapshot's files come through the
// user's mirrors, the snapshot's at http://, with Ubuntu's own addresses
// asked of no one else: each is checked with Ubuntu's keys as from Ubuntu,
// so a mirror's changed file is refused, and a failure names the mirror.
func TestThroughMirrors(t *testing.T) {
	t.Parallel()
	k := ubuntutest.NewKey()
	mux := http.NewServeMux()
	mux.Handle("/cloud/releases/", http.StripPrefix("/cloud/releases/", http.FileServer(http.Dir("testdata"))))
	mux.Handle("/snap/ubuntu/", http.StripPrefix("/snap/ubuntu/", http.FileServer(http.Dir(snapshotDir(t, k, nil)))))
	mux.Handle("/other/ubuntu/", http.StripPrefix("/other/ubuntu/", http.FileServer(http.Dir(snapshotDir(t, ubuntutest.NewKey(), nil)))))
	plain, secure := httptest.NewServer(mux), httptest.NewTLSServer(mux)
	t.Cleanup(plain.Close)
	t.Cleanup(secure.Close)
	// finder is a Finder at Ubuntu's own addresses, whose snapshot service
	// has its mirror at snap.
	finder := func(snap string) *Finder {
		n, err := fetch.NewNet(map[string]string{"cloud-images.ubuntu.com": secure.URL + "/cloud", "snapshot.ubuntu.com": plain.URL + snap}, strings.ToLower)
		if err != nil {
			t.Fatal(err)
		}
		f := New(n, assets.FS, "")
		f.Arch, f.RetryDelay = "arm64", time.Millisecond
		for _, c := range []*fetch.Client{f.Client, f.Lists} {
			c.Transport().TLSClientConfig = secure.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
			c.Transport().Proxy = nil
			c.Transport().DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
				if !strings.HasPrefix(addr, "127.0.0.1:") {
					t.Errorf("asked %s", addr)
					return nil, errors.New("not a mirror")
				}
				return new(net.Dialer).DialContext(ctx, network, addr)
			}
		}
		return f
	}
	f := finder("/snap")
	if got, err := f.Newest(t.Context(), ""); err != nil || got.Release != "release-20261016" {
		t.Errorf("Newest: %+v, %v", got, err)
	}
	if _, err := f.Release(t.Context(), "release-20200101"); err == nil {
		t.Error("a release the mirror lacks was found")
	} else {
		wantMsg(t, err, "no_ubuntu_image", "release=release-20200101", "url="+secure.URL+"/cloud/releases/"+Series, "version="+Version)
	}
	f.Assets, f.Now = keyFS(k.Keyring), then
	if p, _, err := f.Snapshot(t.Context(), snapshotAt); err != nil || len(p.InRelease) != 3 {
		t.Errorf("Snapshot: %+v, %v", p, err)
	}
	at := plain.URL + "/other/ubuntu/" + snapshotAt + "/dists/" + Series + "/InRelease"
	f = finder("/other")
	f.Assets, f.Now = keyFS(k.Keyring), then
	_, _, err := f.Snapshot(t.Context(), snapshotAt)
	wantMsg(t, err, "snapshot_refused", "suite="+Series, "url="+at, "why=it has no valid signature from Ubuntu's archive key")
	f = finder("/none")
	f.Assets, f.Now = keyFS(k.Keyring), then
	_, _, err = f.Snapshot(t.Context(), snapshotAt)
	wantMsg(t, err, "snapshot_unreachable", "url="+strings.Replace(at, "/other/", "/none/", 1))
}
