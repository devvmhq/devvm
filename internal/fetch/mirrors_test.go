package fetch

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// lower stands in for proxy.NormHost, which settings gives a Net.
func lower(host string) string { return strings.TrimSuffix(strings.ToLower(host), ".") }

// netOf is the Net of table.
func netOf(t *testing.T, table map[string]string) Net {
	t.Helper()
	n, err := NewNet(table, lower)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// A recorder is a server that logs each request it gets, as "METHOD
// /path?query", with the headers no plain download has.
type recorder struct {
	*httptest.Server
	mu  sync.Mutex
	got []string
}

func (r *recorder) log() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.got)
}

func newRecorder(t *testing.T, tls bool, h http.HandlerFunc) *recorder {
	t.Helper()
	r := &recorder{}
	serve := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		line := req.Method + " " + req.URL.RequestURI()
		for _, k := range []string{"Authorization", "Cookie", "Referer", "X-Api-Key"} {
			if v := req.Header.Get(k); v != "" {
				line += " " + k + "=" + v
			}
		}
		r.mu.Lock()
		r.got = append(r.got, line)
		r.mu.Unlock()
		h(w, req)
	})
	if tls {
		r.Server = httptest.NewTLSServer(serve)
	} else {
		r.Server = httptest.NewServer(serve)
	}
	t.Cleanup(r.Close)
	return r
}

// onlyHere has c reach this machine's own servers alone, trusting theirs:
// a dial anywhere else fails, and is in the list it returns.
func onlyHere(t *testing.T, c *Client) (dialed func() []string) {
	t.Helper()
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(srv.Close)
	trusting, _ := srv.Client().Transport.(*http.Transport)
	tr := c.Transport()
	tr.TLSClientConfig, tr.Proxy = trusting.TLSClientConfig.Clone(), nil
	var mu sync.Mutex
	var out []string
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if !strings.HasPrefix(addr, "127.0.0.1:") {
			mu.Lock()
			defer mu.Unlock()
			out = append(out, addr)
			return nil, errors.New("a dial outside this machine: " + addr)
		}
		return new(net.Dialer).DialContext(ctx, network, addr)
	}
	return func() []string { mu.Lock(); defer mu.Unlock(); return slices.Clone(out) }
}

// At is where a request goes: a host of the table, in any case, with a
// trailing dot or a port, has its scheme and host replaced by its
// mirror's, the mirror's path before its own, and its path and query kept
// as they're written. Any other host, a name under one of the table's and
// one that only starts like it included, stays.
func TestMirrorAt(t *testing.T) {
	t.Parallel()
	n := netOf(t, map[string]string{
		"github.com":          "https://mirror.example/repository/github/",
		"snapshot.ubuntu.com": "http://10.0.0.5:8081",
		"deep.example":        "https://mirror.example/a%2Fb",
	})
	c := NewClient(n, time.Minute, HTTPSOnly)
	for in, want := range map[string]string{
		"https://github.com/devvmhq/base":      "https://mirror.example/repository/github/devvmhq/base",
		"https://GitHub.com./x":                "https://mirror.example/repository/github/x",
		"https://github.com:443/x":             "https://mirror.example/repository/github/x",
		"http://github.com/x?a=1&b=%2F":        "https://mirror.example/repository/github/x?a=1&b=%2F",
		"https://github.com/a%2Fb/c%20d":       "https://mirror.example/repository/github/a%2Fb/c%20d",
		"https://github.com":                   "https://mirror.example/repository/github",
		"https://snapshot.ubuntu.com/ubuntu/":  "http://10.0.0.5:8081/ubuntu/",
		"https://deep.example/x":               "https://mirror.example/a%2Fb/x",
		"https://api.github.com/x":             "",
		"https://github.com.example.net/x":     "",
		"https://mirror.example/repository":    "",
		"file:///tmp/x":                        "",
		"https://example.net/?u=github.com":    "",
		"https://example.net/github.com":       "",
		"https://user@example.net#github.com/": "",
	} {
		at, mirrored := c.At(in)
		if want == "" {
			want = in
			if mirrored {
				t.Errorf("At(%s) is mirrored", in)
			}
		} else if !mirrored {
			t.Errorf("At(%s) isn't mirrored", in)
		}
		if at != want {
			t.Errorf("At(%s) = %s, want %s", in, at, want)
		}
	}
	if at, mirrored := NewClient(Net{}, time.Minute, HTTPSOnly).At("https://github.com/x"); mirrored || at != "https://github.com/x" {
		t.Errorf("the zero Net: %s, %v", at, mirrored)
	}
	for _, bad := range []string{"", "mirror.example", "ftp://mirror.example", "https://", "https://me:pw@mirror.example", "https://mirror.example/?x", "https://mirror.example/?", "https://mirror.example/#x"} {
		if _, err := NewNet(map[string]string{"github.com": bad}, lower); err == nil {
			t.Errorf("NewNet took the address %q", bad)
		}
	}
	if n, err := NewNet(nil, lower); err != nil || n != (Net{}) {
		t.Errorf("no table: %v, %v", n, err)
	}
}

// Every hop goes through the table: the first request, a redirect from the
// mirror back to a host of the table, and one from a host that isn't in it
// to one that is. No host of the table is ever dialed. What comes is still
// checked: a mirror's wrong file is refused, and the failure names the
// last mirror on the way, one that only a redirect reached too.
func TestMirrorEveryHop(t *testing.T) {
	t.Parallel()
	mirror := newRecorder(t, true, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/github/latest":
			http.Redirect(w, r, "https://assets.example.com/file?sig=a%2Fb", http.StatusFound)
		case "/assets/file":
			http.ServeContent(w, r, "", time.Time{}, strings.NewReader("the file")) // with ranges
		default:
			http.NotFound(w, r)
		}
	})
	direct := newRecorder(t, true, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://github.com/latest", http.StatusFound)
	})
	c := NewClient(netOf(t, map[string]string{
		"github.com": mirror.URL + "/github", "assets.example.com": mirror.URL + "/assets", "unused.example": mirror.URL,
	}), time.Minute, HTTPSOnly)
	dialed := onlyHere(t, c)
	path := filepath.Join(t.TempDir(), "f")
	if err := Download(t.Context(), c, direct.URL+"/start", path, sumOf("the file"), 100); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "the file" { //nolint:gosec // the test's own file
		t.Errorf("%q, %v", got, err)
	}
	// No Referer either: neither a mirror's address nor a signed one goes on.
	if got, want := mirror.log(), []string{"GET /github/latest", "GET /assets/file?sig=a%2Fb"}; !slices.Equal(got, want) {
		t.Errorf("the mirror got %q, want %q", got, want)
	}
	if got := dialed(); len(got) != 0 {
		t.Errorf("dialed %q", got)
	}
	from := mirror.URL + "/assets/file: "
	for _, at := range []string{"https://github.com/latest", direct.URL + "/start"} {
		err := Download(t.Context(), c, at, path, sumOf("another"), 100)
		if !errors.Is(err, ErrChecksum) || !strings.HasPrefix(err.Error(), from) {
			t.Errorf("a wrong file from the mirror, asked for at %s: %v", at, err)
		}
		err = Resumable{URL: at, Path: path, SHA256: sumOf("another"), Limit: 100, Stall: time.Minute, Tries: 1}.Download(t.Context(), c)
		if !errors.Is(err, ErrChecksum) || !strings.HasPrefix(err.Error(), from) {
			t.Errorf("a wrong file from the mirror, resumable, asked for at %s: %v", at, err)
		}
		_, got := Get(t.Context(), c, at, 3)
		small := Resumable{URL: at, Path: path, SHA256: sumOf("the file"), Limit: 3, Stall: time.Minute, Tries: 1}
		whole := small.Download(t.Context(), c)
		// Its part is the file's start, and the rest is over the limit.
		if err := os.WriteFile(path+".part", []byte("the"), 0o600); err != nil {
			t.Fatal(err)
		}
		for name, err := range map[string]error{
			"Get": got, "Download": Download(t.Context(), c, at, path, sumOf("the file"), 3), "Resumable": whole, "Resumable, the rest": small.Download(t.Context(), c),
		} {
			if !errors.Is(err, ErrTooLarge) || !strings.HasPrefix(err.Error(), from) {
				t.Errorf("%s, too much from the mirror, asked for at %s: %v", name, at, err)
			}
		}
		if data, got, err := GetFrom(t.Context(), c, at, 100); err != nil || string(data) != "the file" || got+": " != from {
			t.Errorf("GetFrom(%s) = %q from %s, %v", at, data, got, err)
		}
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the wrong file was kept: %v", err)
	}
	var se *StatusError
	if _, err := Get(t.Context(), c, "https://github.com/gone", 10); !errors.As(err, &se) || se.URL != mirror.URL+"/github/gone" {
		t.Errorf("a 404 from the mirror: %v", err)
	}
	if got := c.net.Unused(); !slices.Equal(got, []string{"unused.example"}) {
		t.Errorf("unused: %q", got)
	}
}

// A 404 from the storage that a mirror sends a request on to is the
// mirror's, which the failure names, and one from a host no mirror was on
// the way to isn't. No failure shows a query, a user or a fragment that a
// redirect gave, as it may be signed: not an answer's, a connection's, a
// refused redirect's or that of one to what isn't an address.
func TestMirrorFailures(t *testing.T) {
	t.Parallel()
	storage := newRecorder(t, true, http.NotFound)
	mirror := newRecorder(t, true, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, storage.URL+"/blob?sig=mirrors", http.StatusFound)
	})
	github := newRecorder(t, true, func(w http.ResponseWriter, r *http.Request) {
		to := map[string]string{ //nolint:gosec // G101: a made-up user, which no failure may show
			"/mirrored": "https://assets.example.com/file", "/down": "https://127.0.0.1:1/x", "/plain": storage.URL + "/x",
			"/garbled": "https://storage.example/%zz", "/user": "https://me:sig=x@assets.example.com/file",
			"/own": mirror.URL + "/gone", "/opaque": "https:me:sig=x@assets.example.com/file",
			"/one": "https:/me:sig=x@assets.example.com/file", "/three": "https:///me:sig=x@assets.example.com/file", "/down-one": "http:/me:sig=x@assets.example.com/file",
		}[r.URL.Path]
		w.Header().Set("Location", to+"?sig=githubs#sig=too") // as it is, where http.Redirect would mend it
		w.WriteHeader(http.StatusFound)
	})
	c := NewClient(netOf(t, map[string]string{"assets.example.com": mirror.URL + "/assets"}), time.Minute, HTTPSOnly)
	onlyHere(t, c)
	for path, lacks := range map[string]string{"/mirrored": mirror.URL + "/assets/file", "/plain": "", "/down": "", "/garbled": "", "/user": "", "/own": mirror.URL + "/gone", "/opaque": "", "/one": "", "/three": "", "/down-one": ""} {
		_, err := Get(t.Context(), c, github.URL+path, 10)
		if at, ok := MirrorLacks(err); err == nil || at != lacks || ok != (lacks != "") {
			t.Errorf("%s: %v, lacked by %q, want %q", path, err, at, lacks)
		}
		if err != nil && strings.Contains(err.Error(), "sig=") {
			t.Errorf("%s: %v shows a signature", path, err)
		}
	}
	// A redirect to the address asked for, but for a user and a fragment.
	self := newRecorder(t, true, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "http://me:sig=x@"+r.Host+r.URL.Path+"#sig=y")
		w.WriteHeader(http.StatusFound)
	})
	if _, err := Get(t.Context(), c, self.URL+"/x", 10); !errors.Is(err, ErrRedirect) || strings.Contains(err.Error(), "sig=") {
		t.Errorf("a redirect to itself: %v", err)
	}
	// One that net/http can't read as a header, which it would quote. Its
	// server writes headers it checks, so this one writes its own.
	raw := newRecorder(t, true, func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_, _ = io.WriteString(conn, "HTTP/1.1 302 Found\r\nLocation: http://h\x01/sig=x\r\nContent-Length: 0\r\n\r\n")
		_ = conn.Close()
	})
	if _, err := Get(t.Context(), c, raw.URL+"/x", 10); err == nil || !strings.Contains(err.Error(), raw.URL+"/x") || strings.Contains(err.Error(), "sig=") {
		t.Errorf("a redirect net/http can't read: %v", err)
	}
	// One that goes round, by a path alone: the failure names the server.
	round := newRecorder(t, true, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "/round?sig=x#sig=y")
		w.WriteHeader(http.StatusFound)
	})
	if _, err := Get(t.Context(), c, round.URL+"/x", 10); !errors.Is(err, ErrRedirect) || !strings.Contains(err.Error(), round.URL+"/round") || strings.Contains(err.Error(), "sig=") {
		t.Errorf("redirects that go round: %v", err)
	}
	if got := Shown("https://me:pw@host.example/a%2Fb?sig=x#y"); got != "https://host.example/a%2Fb" {
		t.Errorf("Shown = %s", got)
	}
	if _, err := Get(t.Context(), c, "https://127.0.0.1:1/x?page=2", 10); err == nil || !strings.Contains(err.Error(), "?page=2") {
		t.Errorf("the query asked for: %v", err)
	}
}

// A Resumable download goes to the mirror too, and asks it for the rest.
func TestMirrorResume(t *testing.T) {
	t.Parallel()
	mirror := newRecorder(t, true, func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "", time.Time{}, strings.NewReader("the file"))
	})
	c := NewClient(netOf(t, map[string]string{"github.com": mirror.URL}), time.Minute, HTTPSOnly)
	dialed := onlyHere(t, c)
	path := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(path+".part", []byte("the "), 0o600); err != nil {
		t.Fatal(err)
	}
	d := Resumable{URL: "https://github.com/f", Path: path, SHA256: sumOf("the file"), Limit: 100, Stall: time.Minute, Tries: 1}
	if err := d.Download(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	if got := mirror.log(); !slices.Equal(got, []string{"GET /f"}) || len(dialed()) != 0 {
		t.Errorf("the mirror got %q, and dialed %q", got, dialed())
	}
}

// Nothing but a plain download reaches a mirror: a request with a token or
// a login, however it carries it, is refused before anything is sent, at
// the first request and at a redirect, to the mirror's host through the
// table or by its own address, and isn't tried again. The same request to
// a host without a mirror goes there, and the caller's request stays as it
// was.
func TestMirrorOnlyPlainDownloads(t *testing.T) {
	t.Parallel()
	mirror := newRecorder(t, true, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("mirrored")) })
	var to string
	direct := newRecorder(t, true, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, to, http.StatusTemporaryRedirect) // keeps a POST and its body
			return
		}
		_, _ = w.Write([]byte("direct"))
	})
	c := NewClient(netOf(t, map[string]string{"github.com": mirror.URL}), time.Minute, HTTPSOnly)
	dialed := onlyHere(t, c)
	header := func(k, v string) func(*http.Request) { return func(r *http.Request) { r.Header.Set(k, v) } }
	carrying := map[string]struct {
		method, body string
		edit         func(*http.Request)
	}{
		"a bearer token":    {"GET", "", header("Authorization", "Bearer secret")},
		"an API key":        {"GET", "", header("X-Api-Key", "secret")},
		"a cookie":          {"GET", "", header("Cookie", "session=secret")},
		"a header unheard":  {"GET", "", header("X-Something-New", "secret")},
		"a lower-case name": {"GET", "", func(r *http.Request) { r.Header["authorization"] = []string{"Bearer secret"} }},
		"a body":            {"POST", "refresh_token=secret", func(*http.Request) {}},
		"a GET's body":      {"GET", "refresh_token=secret", func(*http.Request) {}},
		"a method":          {"DELETE", "", func(*http.Request) {}},
	}
	send := func(name, url string) (*http.Response, error) {
		tc := carrying[name]
		req, err := http.NewRequestWithContext(t.Context(), tc.method, url, strings.NewReader(tc.body))
		if err != nil {
			t.Fatal(err)
		}
		tc.edit(req)
		resp, err := c.Do(req)
		if req.URL.String() != url {
			t.Errorf("%s: the caller's request became %s", name, req.URL)
		}
		return resp, err
	}
	for name := range carrying {
		for _, url := range []string{"https://github.com/x", mirror.URL + "/x"} {
			if resp, err := send(name, url); !errors.Is(err, ErrMirror) || Transient(err) {
				if err == nil {
					_ = resp.Body.Close()
				}
				t.Errorf("%s to %s: %v, want it refused", name, url, err)
			}
		}
		resp, err := send(name, direct.URL+"/x")
		if err != nil {
			t.Errorf("%s to a host without a mirror: %v", name, err)
			continue
		}
		_ = resp.Body.Close()
	}
	// At a redirect, what net/http passes on to another host: it drops
	// Authorization and Cookie itself, and keeps the rest.
	for _, to = range []string{"https://github.com/x", mirror.URL + "/x"} {
		for _, name := range []string{"an API key", "a header unheard", "a body", "a method"} {
			resp, err := send(name, direct.URL+"/redirect")
			if !errors.Is(err, ErrMirror) {
				if err == nil {
					_ = resp.Body.Close()
				}
				t.Errorf("%s, redirected to %s: %v, want it refused", name, to, err)
			}
		}
	}
	for _, to = range []string{"https://me:secret@github.com/x", strings.Replace(mirror.URL, "https://", "https://me:secret@", 1) + "/x"} {
		if _, err := Get(t.Context(), c, direct.URL+"/redirect", 10); !errors.Is(err, ErrMirror) {
			t.Errorf("a redirect to %s: %v, want it refused", to, err)
		}
	}
	if _, err := Get(t.Context(), c, "https://me:secret@github.com/x", 10); !errors.Is(err, ErrMirror) {
		t.Errorf("a user in the address: %v, want it refused", err)
	}
	if got := mirror.log(); len(got) != 0 {
		t.Errorf("the mirror got %q, want nothing", got)
	}
	// The control: a plain download gets there.
	if body, err := Get(t.Context(), c, "https://github.com/x", 10); err != nil || string(body) != "mirrored" {
		t.Errorf("a plain download: %q, %v", body, err)
	}
	if got := dialed(); len(got) != 0 {
		t.Errorf("dialed %q", got)
	}
}

// The redirect policy holds with mirrors: an HTTPSOnly client takes no
// http:// mirror and no redirect to http. A SameScheme one takes a mirror
// at http://, which the user chose, for an https address, and lets it go
// on to https, but never from https to http, nor to a file.
func TestMirrorSchemes(t *testing.T) {
	t.Parallel()
	secure := newRecorder(t, true, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("tls")) })
	var plainURL string
	plain := newRecorder(t, false, func(w http.ResponseWriter, r *http.Request) {
		to := map[string]string{
			"/m/to-https": secure.URL + "/x", "/m/to-file": "file:///etc/hosts", "/m/to-http": plainURL + "/m/x",
			"/m/back": "https://snapshot.ubuntu.com/back",
		}[r.URL.Path]
		if to != "" {
			http.Redirect(w, r, to, http.StatusFound)
			return
		}
		_, _ = w.Write([]byte("plain"))
	})
	plainURL = plain.URL
	down := newRecorder(t, true, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plainURL+"/x", http.StatusFound)
	})
	n := netOf(t, map[string]string{"snapshot.ubuntu.com": plainURL + "/m", "github.com": down.URL})
	for _, tc := range []struct {
		name string
		r    Redirects
		url  string
		want string // the body, "" for a refused redirect
	}{
		{"an http mirror", SameScheme, "https://snapshot.ubuntu.com/x", "plain"},
		{"an http mirror's redirect to http", SameScheme, "https://snapshot.ubuntu.com/to-http", "plain"},
		{"an http mirror's redirect to https", SameScheme, "https://snapshot.ubuntu.com/to-https", "tls"},
		{"an http mirror's redirect to a file", SameScheme, "https://snapshot.ubuntu.com/to-file", ""},
		{"an http mirror's redirect to the host it's for, for ever", SameScheme, "https://snapshot.ubuntu.com/back", ""},
		{"an https mirror's redirect to http", SameScheme, "https://github.com/x", ""},
		{"an https mirror's redirect to http, https only", HTTPSOnly, "https://github.com/x", ""},
		{"an http mirror, https only", HTTPSOnly, "https://snapshot.ubuntu.com/x", ""},
		{"a redirect to https from http without a mirror", SameScheme, strings.Replace(plainURL, "/m", "", 1) + "/m/to-https", ""},
	} {
		if tc.name == "a redirect to https from http without a mirror" {
			n = netOf(t, map[string]string{"github.com": down.URL})
		}
		c := NewClient(n, time.Minute, tc.r)
		onlyHere(t, c)
		body, err := Get(t.Context(), c, tc.url, 100)
		switch {
		case tc.want == "" && (!errors.Is(err, ErrRedirect) || Transient(err)):
			t.Errorf("%s: %q, %v, want a refused redirect", tc.name, body, err)
		case tc.want != "" && (err != nil || string(body) != tc.want):
			t.Errorf("%s: %q, %v, want %s", tc.name, body, err, tc.want)
		}
	}
}

// A mirror's own address is known however a redirect writes it: in
// another case, with a trailing dot or with its scheme's own port.
func TestMirrorItself(t *testing.T) {
	t.Parallel()
	n := netOf(t, map[string]string{"github.com": "https://mirror.example/github", "snapshot.ubuntu.com": "http://10.0.0.5:8081"})
	for in, want := range map[string]bool{
		"https://mirror.example/x": true, "https://MIRROR.example.:443/": true, "http://10.0.0.5:8081/": true,
		"http://mirror.example/x": false, "https://mirror.example:8443/": false, "http://10.0.0.5/": false, "https://github.com/": false,
	} {
		u, err := url.Parse(in)
		if err != nil {
			t.Fatal(err)
		}
		if got := n.is(u); got != want {
			t.Errorf("is(%s) = %v", in, got)
		}
	}
}

// A table that can't be read refuses every request with why, to any host,
// as any may be one it names, and isn't tried again.
func TestBrokenNet(t *testing.T) {
	t.Parallel()
	why := errors.New("config.toml:3: what's wrong")
	srv := newRecorder(t, true, func(http.ResponseWriter, *http.Request) {})
	n := BrokenNet(why)
	c := NewClient(n, time.Minute, HTTPSOnly)
	onlyHere(t, c)
	_, err := Get(t.Context(), c, srv.URL, 10)
	if !errors.Is(err, ErrMirror) || !errors.Is(err, why) || Transient(err) || len(srv.log()) != 0 {
		t.Errorf("%v, and the server got %q", err, srv.log())
	}
	if at, mirrored := c.At(srv.URL); at != srv.URL || mirrored {
		t.Errorf("At: %s, %v", at, mirrored)
	}
	if n.Err() == nil || (Net{}).Err() != nil || len(n.Unused()) != 0 {
		t.Errorf("Err: %v, %v; unused %q", n.Err(), Net{}.Err(), n.Unused())
	}
}

// Nothing is unused before the run asked for anything, so a command that
// downloads nothing names nothing.
func TestMirrorUnusedBeforeAny(t *testing.T) {
	t.Parallel()
	if got := netOf(t, map[string]string{"github.com": "https://mirror.example"}).Unused(); got != nil {
		t.Errorf("unused: %q", got)
	}
	if got := (Net{}).Unused(); got != nil {
		t.Errorf("the zero Net's: %q", got)
	}
}
