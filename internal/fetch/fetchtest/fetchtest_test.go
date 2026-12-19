package fetchtest

import (
	"crypto/x509"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

// The mirror answers as Nexus does: it follows an upstream's redirect
// itself, so a client sees the file at the mirror's own address, gives a
// part of a file it has, keeps what it answered, found or not, until it's
// forgotten, and records each request and its headers. A HEAD for a file
// it hasn't kept isn't found, and nor is it for a GET after that.
func TestMirror(t *testing.T) {
	body := "one"
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repo/latest":
			http.Redirect(w, r, "/repo/file", http.StatusFound)
		case "/repo/file":
			w.Header().Set("Content-Type", "application/x-one")
			_, _ = w.Write([]byte(body))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(up.Close)
	roots := x509.NewCertPool()
	roots.AddCert(up.Certificate())
	m := NewMirror(map[string]string{"/up": up.URL + "/repo", "/gone": "https://127.0.0.1:1", "/bad": "://"}, roots)
	t.Cleanup(m.Close)
	block, _ := pem.Decode(m.CA())
	if block == nil || !slices.Equal(block.Bytes, m.Certificate().Raw) {
		t.Fatal("CA isn't the mirror's certificate")
	}
	c := &http.Client{Transport: &http.Transport{}}
	c.Transport.(*http.Transport).TLSClientConfig = m.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	c.Transport.(*http.Transport).TLSClientConfig.RootCAs = m.Roots()
	ask := func(method, path, part string) (code int, end, got string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, m.URL+path, http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		if part != "" {
			req.Header.Set("Range", part)
		}
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, resp.Request.URL.Path, string(b)
	}
	for _, tc := range []struct {
		method, path, part string
		code               int
		want               string
		before             func()
	}{
		{"GET", "/up/latest", "", 200, "one", nil},
		{"GET", "/up/latest", "", 200, "one", func() { body = "two" }},
		{"GET", "/up/file", "bytes=1-", 206, "wo", nil},
		{"GET", "/up/latest", "", 200, "two", func() { m.Forget("latest") }},
		{"HEAD", "/up/latest", "", 200, "", nil},
		{"HEAD", "/up/file?x=1", "", 404, "", nil},
		{"GET", "/up/file?x=1", "", 404, "404 page not found\n", nil},
		{"GET", "/up/none", "", 404, "404 page not found\n", nil},
		{"GET", "/elsewhere", "", 404, "404 page not found\n", nil},
		{"GET", "/gone/x", "", 404, "404 page not found\n", nil},
		{"GET", "/bad/x", "", 404, "404 page not found\n", nil},
	} {
		if tc.before != nil {
			tc.before()
		}
		code, end, got := ask(tc.method, tc.path, tc.part)
		if code != tc.code || got != tc.want || "/"+end[1:] != tc.path[:len(end)] {
			t.Errorf("%s %s: %d %q at %s, want %d %q", tc.method, tc.path, code, got, end, tc.code, tc.want)
		}
	}
	if got := m.Log(); len(got) != 11 || got[0] != "GET /up/latest" || got[5] != "HEAD /up/file?x=1" {
		t.Errorf("Log: %q", got)
	}
	if got := m.Headers(); !slices.Equal(got, []string{"Accept-Encoding", "Range", "User-Agent"}) {
		t.Errorf("Headers: %q", got)
	}
}
