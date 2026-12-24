package fetch

import (
	"cmp"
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
	serve http.HandlerFunc // set before its first request
	mu    sync.Mutex
	got   []string
}

func (r *recorder) log() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.got)
}

func newRecorder(t *testing.T, tls bool, h http.HandlerFunc) *recorder {
	t.Helper()
	r := &recorder{serve: h}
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
		r.serve(w, req)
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

// Table gives each host's mirror as the table has it, for a build's own
// variables: none for the zero Net, and why for one that can't be read.
func TestNetTable(t *testing.T) {
	got, err := netOf(t, map[string]string{"github.com": "https://mirror.example/gh/"}).Table()
	if err != nil || len(got) != 1 || got["github.com"] != "https://mirror.example/gh" {
		t.Errorf("%v, %v", got, err)
	}
	if got, err := (Net{}).Table(); got != nil || err != nil {
		t.Errorf("the zero Net: %v, %v", got, err)
	}
	broken := errors.New("broken")
	if _, err := BrokenNet(broken).Table(); !errors.Is(err, broken) {
		t.Errorf("a broken table: %v", err)
	}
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

// badHeader answers a request with a header net/http can't read, whose
// text its error would quote.
func badHeader(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nX-Bad: secret\x01\r\nContent-Length: 0\r\n\r\n")
		_ = conn.Close()
	}
}

// A redirect written wrong, so that its user and password land in the
// path or the scheme, shows neither, however the request fails: refused,
// answered by a mirror with a 404, cut, or sent round, whatever redirects
// the client follows.
func TestRedirectHidesUser(t *testing.T) {
	t.Parallel()
	for _, to := range []string{
		"///me:secret@host.example/x", "///me:pa@sec@host.example/x", "///me:sec/ret@host.example/x", "///me:secret%40host.example/x", "/\\me:secret@host.example/x",
		"///me:sec#ret@host.example/x", "///me:sec?ret@host.example/x", "///me:sec?ret%40host.example/x", "///me:secret#@host.example/x",
		"me:secret@host.example/x", "me://secret@host.example/x", "https:me:secret@host.example/x", "https:/me:secret@host.example/x",
	} {
		for how, then := range map[string]http.HandlerFunc{
			"a 404": http.NotFound,
			"cut":   func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) },
			"round": func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Location", to)
				w.WriteHeader(http.StatusFound)
			},
		} {
			srv := newRecorder(t, true, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/start" {
					then(w, r)
					return
				}
				w.Header().Set("Location", to)
				w.WriteHeader(http.StatusFound)
			})
			for _, r := range []Redirects{HTTPSOnly, SameScheme} {
				c := NewClient(netOf(t, map[string]string{"github.com": srv.URL}), time.Minute, r)
				onlyHere(t, c)
				_, err := Get(t.Context(), c, "https://github.com/start", 10)
				if err == nil || strings.Contains(err.Error(), "me:") || strings.Contains(err.Error(), "sec") || strings.Contains(err.Error(), "to me") {
					t.Errorf("a redirect to %s, %s, with the policy %d: %v, want a failure without its user", to, how, r, err)
				}
			}
		}
	}
	for in, want := range map[string]string{ //nolint:gosec // G101: made-up users, which Shown leaves out
		"https://host.example/me:secret@other.example/x":   "https://host.example/...@other.example/x",
		"https://host.example/me:pa@ss@other.example/x":    "https://host.example/...@other.example/x",
		"https://host.example/me:secret%40other.example/x": "https://host.example/...%40other.example/x",
		"https://host.example/me:sec?ret@other.example/x":  "https://host.example/...",
		"https://host.example/me:sec#ret@other.example/x":  "https://host.example/...",
		"///me:secret@other.example/x":                     "/...@other.example/x",
		"me:secret@host.example/x":                         "another address",
		"https:///me:secret@host.example/x":                "https:",
		"https://host.example/a%2Fb":                       "https://host.example/a%2Fb",
	} {
		if got := Shown(in); got != want {
			t.Errorf("Shown(%s) = %s, want %s", in, got, want)
		}
	}
}

// A redirect after one written wrong may keep part of its address, and not
// the @ that gave the user away: no failure shows the user, however many
// redirects follow. With no @ in any address on the way, each is named,
// path and all.
func TestRedirectHidesUserLater(t *testing.T) {
	t.Parallel()
	const ordinary = "/some/file"
	for _, to := range []string{
		"///me:sec#ret@host.example/x", "///me:sec?ret@host.example/x", "///me:sec/ret@host.example/x", "/me:sec#ret%40host.example/x",
		"https://github.com//me:sec#ret@host.example/x", "https://github.com/me:sec?ret@host.example/x", ordinary,
	} {
		for _, next := range []string{"", "?hop=", "y?hop=", "../y?hop="} {
			for how, end := range map[string]http.HandlerFunc{
				"a 404":      http.NotFound,
				"cut":        func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) },
				"to no host": func(w http.ResponseWriter, _ *http.Request) { redirectTo(w, "https:///x") },
			} {
				srv := newRecorder(t, true, func(w http.ResponseWriter, r *http.Request) {
					hop := r.URL.Query().Get("hop")
					switch {
					case r.URL.Path == "/start":
						redirectTo(w, to)
					case next == "" || hop == "xx":
						end(w, r)
					default:
						redirectTo(w, next+hop+"x")
					}
				})
				c := NewClient(netOf(t, map[string]string{"github.com": srv.URL}), time.Minute, HTTPSOnly)
				onlyHere(t, c)
				_, err := Get(t.Context(), c, "https://github.com/start", 10)
				if err == nil || strings.Contains(err.Error(), "me:") || strings.Contains(err.Error(), "sec") {
					t.Errorf("a redirect to %s, then %q, %s: %v, want a failure without its user", to, next, how, err)
				}
				if to == ordinary && next != "../y?hop=" && (err == nil || !strings.Contains(err.Error(), srv.URL+"/some/")) {
					t.Errorf("a redirect to %s, then %q, %s: %v doesn't name it", to, next, how, err)
				}
			}
		}
	}
}

// The same goes when the server writes the path that held the user again,
// alone or at any host, a mirrored one included, whether devvm refuses
// that redirect or follows it, and for where a HEAD ends. No server learns
// the address before its own (Referer).
func TestRedirectHidesUserElsewhere(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		to       string // the first redirect, "" for one written wrong
		next     string // SELF is the server's own address
		mirrored bool
		want     string
	}{
		"a user in its place, then in a path": {to: "https://me:sec@example.com/x", next: "SELF//me:sec/cut", want: "SELF/..."},      //nolint:gosec // G101: a made-up user, which no failure may show
		"a user in its place, then a path":    {to: "https://me:sec@example.com/x", next: "/y/cut", want: "https://example.com/..."}, //nolint:gosec // G101: as above
		"a path, round and round":             {next: "/me:sec/round", want: "too many"},
		"http":                                {next: "http://example.com//me:sec/", want: "http://example.com/..."},
		"another host":                        {next: "SELF//me:sec/cut", want: "SELF/..."},
		"the same host with a port":           {next: "https://example.com:443//me:sec/cut", want: "https://example.com:443/..."},
		"no host":                             {next: "https:///me:sec/", want: "no host"},
		"a mirror":                            {next: "https://example.com/me:sec/", mirrored: true, want: "SELF/..."},
		"a mirror, then its own":              {next: "/me:sec/", mirrored: true, want: "SELF/..."},
	} {
		srv := newRecorder(t, true, nil)
		next := strings.ReplaceAll(tc.next, "SELF", srv.URL)
		srv.serve = func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/start":
				redirectTo(w, cmp.Or(tc.to, "///me:sec#ret@host.example/x"))
			case r.URL.Path == "/x", strings.HasSuffix(r.URL.Path, "/me:sec"), strings.HasSuffix(r.URL.Path, "/round"):
				redirectTo(w, next)
			case strings.HasSuffix(r.URL.Path, "/cut"):
				panic(http.ErrAbortHandler)
			default:
				http.NotFound(w, r)
			}
		}
		n := Net{}
		if tc.mirrored {
			n = netOf(t, map[string]string{"example.com": srv.URL})
		}
		c := NewClient(n, time.Minute, HTTPSOnly)
		onlyHere(t, c)
		c.Transport().DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, network, srv.Listener.Addr().String())
		}
		_, err := Get(t.Context(), c, "https://example.com/start", 10)
		if want := strings.ReplaceAll(tc.want, "SELF", srv.URL); err == nil || strings.Contains(err.Error(), "me:") || strings.Contains(err.Error(), "sec") || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want a failure with %s and without its user", name, err, want)
		}
		for _, line := range srv.log() {
			if strings.Contains(line, "Referer") {
				t.Errorf("%s: a server got %s", name, line)
			}
		}
	}
	srv := newRecorder(t, true, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/start":
			redirectTo(w, "///me:sec#ret@host.example/x")
		case strings.HasSuffix(r.URL.Path, "/me:sec"):
			redirectTo(w, "/me:sec/end")
		}
	})
	c := NewClient(Net{}, time.Minute, HTTPSOnly)
	onlyHere(t, c)
	if end, err := Resolve(t.Context(), c, srv.URL+"/start"); err != nil || Shown(end) != srv.URL+"/..." {
		t.Errorf("Resolve = %s, %v, shown as %s", end, err, Shown(end))
	}
}

// redirectTo answers with a redirect to an address as it's written, where
// http.Redirect would mend it.
func redirectTo(w http.ResponseWriter, to string) {
	w.Header().Set("Location", to)
	w.WriteHeader(http.StatusFound)
}

// No failure to get an address that a server gave shows its user, its
// password or its query, whether the request can't be made, gets no
// answer, a refusal, too much or a redirect, or goes to a mirror, where
// the same address asked for by devvm is named whole.
func TestGetGiven(t *testing.T) {
	t.Parallel()
	serve := func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			_, _ = io.WriteString(w, "body")
		case "/large":
			_, _ = io.WriteString(w, strings.Repeat("x", 11))
		case "/cut", "/on/me:sec/cut":
			panic(http.ErrAbortHandler)
		case "/on/me:sec/@x": // the failure names where it goes
			redirectTo(w, "cut")
		default:
			http.NotFound(w, r)
		}
	}
	srv, mirror := newRecorder(t, true, serve), newRecorder(t, true, serve)
	c := NewClient(netOf(t, map[string]string{"mirrored.example": mirror.URL}), time.Minute, HTTPSOnly)
	onlyHere(t, c)
	if body, err := GetGiven(t.Context(), c, srv.URL+"/ok?sig=sec", 10); err != nil || string(body) != "body" {
		t.Errorf("GetGiven = %q, %v", body, err)
	}
	host := strings.TrimPrefix(srv.URL, "https://")
	for address, want := range map[string]string{
		"https://me:sec@" + host + "/gone?sig=sec":   srv.URL + "/gone",
		"https://me:sec@" + host + "/large?sig=sec":  srv.URL + "/large",
		"https://me:sec@" + host + "/cut?sig=sec":    srv.URL + "/cut",
		"https://" + host + "/on/me:sec/@x":          srv.URL + "/...",
		"https://me:sec@refused.example/x?sig=sec":   "https://refused.example/x",
		"https://mirrored.example/gone?sig=sec":      mirror.URL + "/gone",
		"https://mirrored.example/cut?sig=sec":       mirror.URL + "/cut",
		"https://mirrored.example//me:sec#ret@x":     mirror.URL + "/...",
		"https://me:sec@host.example/%zz?sig=sec":    anotherAddress,
		"https://me:sec@host.example:port/x?sig=sec": anotherAddress,
	} {
		_, err := GetGiven(t.Context(), c, address, 10)
		if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "sec") || strings.Contains(err.Error(), "me:") {
			t.Errorf("%s: %v, want a failure that names %s alone", address, err, want)
		}
	}
	if _, err := Get(t.Context(), c, srv.URL+"/gone?page=2", 10); err == nil || !strings.Contains(err.Error(), srv.URL+"/gone?page=2") {
		t.Errorf("an address of the caller's own: %v", err)
	}
}

// A mirror asked first is named at its whole address, an @ in its path
// included, which a user's may have.
func TestMirrorNamedWhole(t *testing.T) {
	t.Parallel()
	mirror := newRecorder(t, true, http.NotFound)
	c := NewClient(netOf(t, map[string]string{"github.com": mirror.URL + "/repos/@infra/github"}), time.Minute, HTTPSOnly)
	onlyHere(t, c)
	want, _ := c.At("https://github.com/f")
	_, err := Get(t.Context(), c, "https://github.com/f", 10)
	if at, ok := MirrorLacks(err); !ok || at != want || at != mirror.URL+"/repos/@infra/github/f" {
		t.Errorf("%v, lacked by %q, want %q", err, at, want)
	}
}

// A redirect to an address with no host, a port alone included, which
// would be this machine's, is refused, saying so and naming the server
// that gave it, without what its own address may hold of a secret, and
// isn't tried again.
func TestRedirectNoHost(t *testing.T) {
	t.Parallel()
	for to, r := range map[string]Redirects{"https:/x": HTTPSOnly, "https:///x": HTTPSOnly, "https:x": HTTPSOnly, "https://:1/x": HTTPSOnly, "http:///x": SameScheme} {
		srv := newRecorder(t, r == HTTPSOnly, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", to)
			w.WriteHeader(http.StatusFound)
		})
		c := NewClient(Net{}, time.Minute, r)
		dialed := onlyHere(t, c)
		_, err := Get(t.Context(), c, srv.URL+"/start", 10)
		if !errors.Is(err, ErrRedirect) || Transient(err) || !strings.Contains(err.Error(), "no host") || !strings.Contains(err.Error(), srv.URL+"/start") {
			t.Errorf("a redirect to %s: %v, want it refused for having no host", to, err)
		}
		if got := dialed(); len(got) != 0 {
			t.Errorf("a redirect to %s: dialed %q", to, got)
		}
	}
	// From an address that a redirect gave, signed and with a user in its path.
	signed := newRecorder(t, true, func(w http.ResponseWriter, r *http.Request) {
		to := "https:///x"
		if r.URL.Path == "/start" {
			to = "/me:secret@host.example/x?sig=x"
		}
		w.Header().Set("Location", to)
		w.WriteHeader(http.StatusFound)
	})
	hops := NewClient(Net{}, time.Minute, HTTPSOnly)
	onlyHere(t, hops)
	if _, err := Get(t.Context(), hops, signed.URL+"/start", 10); !errors.Is(err, ErrRedirect) || !strings.Contains(err.Error(), "from "+signed.URL+"/...@host.example/x to") || strings.Contains(err.Error(), "sig=") {
		t.Errorf("a signed address's redirect to no host: %v", err)
	}
	// The control: a file:// address has no host, and net/http's file
	// server redirects a folder's name to the same name with a slash.
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub", "index.html"), []byte("here"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := NewClient(Net{}, time.Minute, SameScheme)
	c.Transport().RegisterProtocol("file", http.NewFileTransport(http.Dir(dir)))
	if body, err := Get(t.Context(), c, "file:///sub", 10); err != nil || string(body) != "here" {
		t.Errorf("a file's redirect: %q, %v", body, err)
	}
}

// A header net/http can't read may be the server's or a company proxy's,
// and the failure names both, and doesn't quote the header.
func TestBadHeader(t *testing.T) {
	t.Parallel()
	srv := newRecorder(t, true, badHeader(t))
	proxy := newRecorder(t, false, badHeader(t))
	for name, via := range map[string]string{"the server's": "", "the proxy's": proxy.URL} {
		c := NewClient(Net{}, time.Minute, HTTPSOnly)
		onlyHere(t, c)
		if via != "" {
			u, err := url.Parse(via)
			if err != nil {
				t.Fatal(err)
			}
			c.Transport().Proxy = http.ProxyURL(u)
		}
		_, err := Get(t.Context(), c, srv.URL+"/x", 10)
		if err == nil || strings.Contains(err.Error(), "secret") || !strings.Contains(err.Error(), "the server, or a proxy on the way to it") {
			t.Errorf("%s bad header: %v", name, err)
		}
	}
	if got := proxy.log(); len(got) != 1 || !strings.HasPrefix(got[0], "CONNECT ") {
		t.Errorf("the proxy got %q, want one CONNECT", got)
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

// Route gives a program the address a client's request would go to: its
// host's mirror, which then counts as used, or the address itself; and
// fails for a table that can't be read, or an address that isn't one.
func TestNetRoute(t *testing.T) {
	t.Parallel()
	n := netOf(t, map[string]string{"github.com": "https://mirror.example/gh", "cloud-images.ubuntu.com": "https://mirror.example/u"})
	for in, want := range map[string]string{
		"https://github.com/ohmybash/oh-my-bash": "https://mirror.example/gh/ohmybash/oh-my-bash",
		"https://GitHub.com./x":                  "https://mirror.example/gh/x",
		"https://example.com/x":                  "https://example.com/x",
	} {
		if got, err := n.Route(in); err != nil || got != want {
			t.Errorf("%s: %s, %v; want %s", in, got, err, want)
		}
	}
	if got := n.Unused(); !slices.Equal(got, []string{"cloud-images.ubuntu.com"}) {
		t.Errorf("unused %q", got)
	}
	if got, err := (Net{}).Route("https://github.com/x"); err != nil || got != "https://github.com/x" {
		t.Errorf("the zero Net: %s, %v", got, err)
	}
	if _, err := BrokenNet(errors.New("bad")).Route("https://github.com/x"); !errors.Is(err, ErrMirror) {
		t.Errorf("a broken Net: %v", err)
	}
	if _, err := n.Route("https://github.com/%zz"); err == nil {
		t.Error("an address that isn't one")
	}
	// At, which failures name, for no client and for an address that
	// isn't one.
	if at, mirrored := (*Client)(nil).At("https://github.com/x"); at != "https://github.com/x" || mirrored {
		t.Errorf("no client: %s, %v", at, mirrored)
	}
	if at, mirrored := NewClient(n, time.Minute, HTTPSOnly).At("https://github.com/%zz"); at != "https://github.com/%zz" || mirrored {
		t.Errorf("not an address: %s, %v", at, mirrored)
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
