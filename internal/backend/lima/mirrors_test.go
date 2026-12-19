package lima

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/devvmhq/devvm/assets"
	"github.com/devvmhq/devvm/internal/fetch"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/platform"
	"github.com/devvmhq/devvm/internal/ubuntu"
)

// The cloud image downloads through the user's mirror of Ubuntu's host,
// checked against the pin as from Ubuntu: a mirror's other file is
// refused, and one it lacks is said gone, each naming the mirror.
func TestLocalImageThroughMirror(t *testing.T) {
	body := bytes.Repeat([]byte("ubuntu"), 5000)
	served := body
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if served == nil {
			http.NotFound(w, r)
			return
		}
		http.ServeContent(w, r, "img", time.Time{}, bytes.NewReader(served))
	}))
	t.Cleanup(srv.Close)
	n, err := fetch.NewNet(map[string]string{"cloud-images.ubuntu.com": srv.URL + "/cloud"}, strings.ToLower)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(body)
	path := "/releases/resolute/release-20260101/" + ubuntu.File("arm64")
	img := ubuntu.Image{URL: "https://cloud-images.ubuntu.com" + path, Digest: "sha256:" + hex.EncodeToString(sum[:])}
	for _, tc := range []struct {
		name   string
		served []byte
		want   string
	}{
		{"the pinned image", body, ""},
		{"another file", []byte("not ubuntu"), "ubuntu_image_checksum"},
		{"none", nil, "ubuntu_release_gone"},
	} {
		d, _ := sandbox(t)
		l := New(d, assets.FS, &msg.Fake{}, platform.Host{}, "", n, nil)
		tr := l.ImageClient.Transport()
		tr.TLSClientConfig, tr.Proxy = srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone(), nil
		tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			if !strings.HasPrefix(addr, "127.0.0.1:") {
				return nil, errors.New("not the mirror: " + addr)
			}
			return new(net.Dialer).DialContext(ctx, network, addr)
		}
		served = tc.served
		_, err := l.localImage(t.Context(), img)
		if msg.IDOf(err) != tc.want || (tc.want == "") != (err == nil) {
			t.Errorf("%s: %v, want %s", tc.name, err, tc.want)
		}
		if err != nil && !strings.Contains(msg.NamesOf(err), "url="+srv.URL+"/cloud"+path) {
			t.Errorf("%s: %s doesn't name the mirror", tc.name, msg.NamesOf(err))
		}
	}
}
