package assets

import (
	"bytes"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"encoding/pem"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/exectest"
)

// fetchText is devvm-fetch as a build has it in $devvm_fetch_sh.
func fetchText(t *testing.T) string {
	t.Helper()
	b, err := fs.ReadFile(FS, "layers/devvm-fetch")
	must(t, err)
	return strings.TrimSuffix(string(b), "\n")
}

// A fetcher runs devvm-fetch from its text, as a step that comes before
// base.sh does, in a home of its own, with a sleep there that waits for
// nothing, so its tries don't wait on the real clock.
type fetcher struct {
	sh        []string // the shell it runs in
	home, bin string
	env       []string // more of its environment, NAME=value
	vm        string   // a folder that stands for the build VM's /, "" for none
}

// fetchers is a fetcher for each sh here: this machine's, dash (Debian's
// and Ubuntu's) and BusyBox's (Alpine's).
func fetchers(t *testing.T) []*fetcher {
	t.Helper()
	for _, tool := range []string{"curl", "sha256sum", "sha512sum"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("no %s: devvm-fetch runs it", tool)
		}
	}
	var fs []*fetcher
	for _, sh := range [][]string{{"sh"}, {"dash"}, {"busybox", "sh"}} {
		if _, err := exec.LookPath(sh[0]); err != nil {
			continue
		}
		f := &fetcher{sh: sh, home: t.TempDir(), bin: t.TempDir()}
		must(t, exectest.WriteFile(filepath.Join(f.bin, "sleep"), []byte("#!/bin/sh\nexit 0\n"), 0o700))
		fs = append(fs, f)
	}
	return fs
}

// run runs devvm-fetch with args, and returns what it printed.
func (f *fetcher) run(t *testing.T, args ...string) (string, error) {
	t.Helper()
	argv := slices.Concat(f.sh, []string{"-c", inVM(fetchText(t), f.vm), "devvm-fetch"}, args)
	cmd := exec.CommandContext(t.Context(), argv[0], argv[1:]...) //nolint:gosec // G204: devvm's own embedded script, with the test's arguments
	cmd.Env = append([]string{"PATH=" + f.bin + string(os.PathListSeparator) + os.Getenv("PATH"), "HOME=" + f.home}, f.env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// sum256 is s's SHA-256 in hex.
func sum256(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// fetchServer serves body as a file server does (Range), going wrong on
// its first requests as fail says, and records each request's Range:
// "cut" sends a quarter of the body then drops the connection, "500"
// answers that, "whole" sends the whole body (200) whatever range it was
// asked for, "416" says there's no such range, and "other" serves another
// file of the same length.
type fetchServer struct {
	body, other []byte
	fail        []string

	mu     sync.Mutex
	ranges []string
}

func (f *fetchServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	n := len(f.ranges)
	f.ranges = append(f.ranges, r.Header.Get("Range"))
	f.mu.Unlock()
	how := ""
	if n < len(f.fail) {
		how = f.fail[n]
	}
	switch how {
	case "500":
		http.Error(w, "no", http.StatusInternalServerError)
	case "416":
		http.Error(w, "no", http.StatusRequestedRangeNotSatisfiable)
	case "redirect":
		http.Redirect(w, r, "http://"+r.Host+r.URL.Path, http.StatusFound) //nolint:gosec // G710: the test's own server, sending curl back to itself over http
	case "whole":
		_, _ = w.Write(f.body)
	case "other":
		http.ServeContent(w, r, "f", time.Time{}, bytes.NewReader(f.other))
	case "cut":
		cw := &quarterWriter{ResponseWriter: w, left: len(f.body) / 4}
		http.ServeContent(cw, r, "f", time.Time{}, bytes.NewReader(f.body))
		panic(http.ErrAbortHandler) // drops the connection
	default:
		http.ServeContent(w, r, "f", time.Time{}, bytes.NewReader(f.body))
	}
}

// quarterWriter writes no more than left bytes of a body, flushed.
type quarterWriter struct {
	http.ResponseWriter
	left int
}

func (q *quarterWriter) Write(b []byte) (int, error) {
	n := min(len(b), q.left)
	q.left -= n
	n, err := q.ResponseWriter.Write(b[:n])
	if fl, ok := q.ResponseWriter.(http.Flusher); ok {
		fl.Flush()
	}
	if err == nil && n < len(b) {
		panic(http.ErrAbortHandler)
	}
	return n, err
}

// devvm-fetch keeps only a file whose checksum is the one asked for: it
// resumes a download that was cut from where it stopped, takes the whole
// file from a server that won't resume, starts again from nothing when
// there's nothing there to resume or a resume joined two files (the server
// changed it), and fails after five tries that failed.
func TestDevvmFetchTries(t *testing.T) {
	body := bytes.Repeat([]byte("0123456789abcdef"), 4096)
	other := bytes.Repeat([]byte("fedcba9876543210"), 4096)
	quarter, half := "bytes="+strconv.Itoa(len(body)/4)+"-", "bytes="+strconv.Itoa(len(body)/2)+"-"
	for _, tc := range []struct {
		name       string
		fail       []string
		want       bool
		wantRanges []string
	}{
		{name: "whole", want: true, wantRanges: []string{""}},
		{name: "cut", fail: []string{"cut"}, want: true, wantRanges: []string{"", quarter}},
		{name: "cut twice", fail: []string{"cut", "cut"}, want: true, wantRanges: []string{"", quarter, half}},
		{name: "a range answered whole", fail: []string{"cut", "whole"}, want: true, wantRanges: []string{"", quarter}},
		{name: "a range that isn't there", fail: []string{"cut", "416"}, want: true, wantRanges: []string{"", quarter, ""}},
		{name: "the file changed", fail: []string{"cut", "other"}, want: true, wantRanges: []string{"", quarter, ""}},
		{name: "five failures", fail: []string{"500", "500", "500", "500", "500"}, wantRanges: []string{"", "", "", "", ""}},
		{name: "five cuts", fail: []string{"cut", "500", "500", "500", "500"}, wantRanges: []string{"", quarter, quarter, quarter, quarter}},
		// A redirect goes only to https, as devvm's own downloads do.
		{name: "a redirect to http", fail: []string{"redirect", "redirect", "redirect", "redirect", "redirect"}, wantRanges: []string{"", "", "", "", ""}},
	} {
		for _, f := range fetchers(t) {
			t.Run(tc.name+" in "+f.sh[0], func(t *testing.T) {
				s := &fetchServer{body: body, other: other, fail: tc.fail}
				srv := httptest.NewServer(s)
				defer srv.Close()
				dir := t.TempDir()
				out := filepath.Join(dir, "f")
				msgs, err := f.run(t, srv.URL+"/f", sum256(string(body)), out)
				if (err == nil) != tc.want {
					t.Fatalf("devvm-fetch: %v, want success %v:\n%s", err, tc.want, msgs)
				}
				s.mu.Lock()
				got := s.ranges
				s.mu.Unlock()
				if !slices.Equal(got, tc.wantRanges) {
					t.Errorf("ranges asked: %q, want %q\n%s", got, tc.wantRanges, msgs)
				}
				if data, err := os.ReadFile(out); tc.want && !bytes.Equal(data, body) { //nolint:gosec // the test's own temp folder
					t.Errorf("the file: %d bytes, %v", len(data), err)
				}
				left, err := os.ReadDir(dir)
				must(t, err)
				if want := map[bool]int{true: 1}[tc.want]; len(left) != want {
					t.Errorf("it left %v, want %d files", left, want)
				}
			})
		}
	}
}

// devvm-fetch keeps a download only when its checksum is the one given: a
// SHA-256, or a SHA-512 by its length.
func TestDevvmFetch(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	body := "an archive\n"
	must(t, os.WriteFile(src, []byte(body), 0o600))
	s256, s512 := sum256(body), sha512.Sum512([]byte(body))
	for _, f := range fetchers(t) {
		for _, tc := range []struct {
			name, sum string
			ok        bool
		}{
			{"its SHA-256", s256, true},
			{"its SHA-512", hex.EncodeToString(s512[:]), true},
			{"another SHA-256", strings.Repeat("0", 64), false},
			{"another SHA-512", strings.Repeat("0", 128), false},
			{"its SHA-256 twice", strings.Repeat(s256, 2), false},
			{"none", "", false},
		} {
			out := filepath.Join(dir, "out")
			msgs, err := f.run(t, "file://"+src, tc.sum, out)
			_, kept := os.Stat(out)
			if (err == nil) != tc.ok || (kept == nil) != tc.ok {
				t.Errorf("%s, %s: %v, kept %v\n%s", f.sh[0], tc.name, err, kept == nil, msgs)
			}
			_ = os.Remove(out)
		}
		for _, args := range [][]string{nil, {"--url"}, {"--mirror", "x", "y"}, {"https://example.com/x", s256}} {
			if msgs, err := f.run(t, args...); err == nil || !strings.HasPrefix(msgs, "usage: ") {
				t.Errorf("%s: devvm-fetch %q: %v, %q", f.sh[0], args, err, msgs)
			}
		}
	}
}

// A hopServer is an https server that logs each request it gets as "/path",
// with its query, its Range and its login, and has each path in to redirect
// there ("/path resumed" when it's asked for the rest of a file), and any
// other serve the file.
type hopServer struct {
	*httptest.Server
	to map[string]string

	mu  sync.Mutex
	got []string
}

func newHopServer(t *testing.T) *hopServer {
	t.Helper()
	h := &hopServer{to: map[string]string{}}
	h.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		line := r.URL.RequestURI()
		if v := r.Header.Get("Range"); v != "" {
			line += " " + v
		}
		if user, _, ok := r.BasicAuth(); ok {
			line += " as " + user
		}
		h.mu.Lock()
		h.got = append(h.got, line)
		cut := strings.HasPrefix(r.URL.Path, "/cut") && r.Header.Get("Range") == ""
		h.mu.Unlock()
		key := r.URL.Path
		if _, ok := h.to[key+" resumed"]; ok && r.Header.Get("Range") != "" {
			key += " resumed"
		}
		switch to, ok := h.to[key]; {
		case ok:
			w.Header().Set("Location", to) // as it is, where http.Redirect would mend it
			w.WriteHeader(http.StatusFound)
			_, _ = w.Write([]byte("a redirect's page"))
		case cut:
			w.Header().Set("Content-Length", strconv.Itoa(len(hopFile)))
			_, _ = w.Write([]byte(hopFile[:4]))
			_ = http.NewResponseController(w).Flush()
			panic(http.ErrAbortHandler)
		default:
			http.ServeContent(w, r, "", time.Time{}, strings.NewReader(hopFile))
		}
	}))
	t.Cleanup(h.Close)
	return h
}

// hopFile is the file a hopServer serves.
const hopFile = "the file\n"

// log is the requests h got, which it then forgets.
func (h *hopServer) log() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	got := h.got
	h.got = nil
	return got
}

// trust has f's curl trust h's certificate, which every hopServer has.
func (f *fetcher) trust(t *testing.T, h *hopServer) {
	t.Helper()
	ca := filepath.Join(f.home, "ca.pem")
	must(t, os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: h.Certificate().Raw}), 0o600))
	f.env = append(f.env, "CURL_CA_BUNDLE="+ca)
}

// devvm-fetch follows redirects itself. Each goes through DEVVM_MIRRORS as
// the first address does, a cut download goes on from where it stopped
// through them, and there are at most ten. A login, in ~/.curlrc or the
// address, reaches the server it's for alone: no other, and no mirror. No
// failure shows a redirect's query, where a signature may be.
func TestDevvmFetchRedirects(t *testing.T) {
	a, b := newHopServer(t), newHopServer(t)
	at := strings.TrimPrefix(a.URL, "https://")
	a.to = map[string]string{
		"/moved": b.URL + "/file", "/moved-cut": b.URL + "/cut", "/here": "/file?sig=a%2Fb", "/whole": a.URL + "/file",
		"/mirrored": "https://assets.example/x?sig=a%2Fb", "/plain": "http://" + at + "/file?sig=x", "/nowhere": "",
		"/user": strings.Replace(b.URL, "https://", "https://me:sig=x@", 1) + "/gone?sig=x",
	}
	b.to = map[string]string{"/github/latest": "https://Assets.example./x?sig=a%2Fb", "/gone": "http://me:sig=x@" + at + "/x?sig=x"}
	for from, to := range map[string]string{ //nolint:gosec // G101: a made-up login
		"/encoded": "https://github%2eexample/x", "/long": b.URL + "/" + strings.Repeat("x", 8000), "/too-long": b.URL + "/" + strings.Repeat("x", 8192),
		"/d/space": "my file.tgz", "/space-to": b.URL + "/my big file.tgz?a=b c",
		"/glob": "/file?a[1-2]={b,c}", "/escape": b.URL + `/a\033[31mRED\cGONE`,
		"/cut-http resumed": "https://http.example/x", "/cut-login resumed": "https://me:secret@github.example/x",
	} {
		a.to[from] = to
	}
	b.to[`/a\033[31mRED\cGONE`] = "http://" + at + "/x"
	for i := range 11 {
		a.to["/r"+strconv.Itoa(i)] = "/r" + strconv.Itoa(i+1)
	}
	mirrors := "DEVVM_MIRRORS=github.example=" + b.URL + "/github/\nassets.example=" + b.URL + "/assets"
	repeat := func(n int, s ...string) []string { return slices.Repeat(s, n) }
	var ten []string
	for i := 1; i <= 11; i++ {
		ten = append(ten, "/r"+strconv.Itoa(i))
	}
	for _, f := range fetchers(t) {
		f.trust(t, a)
		env := f.env
		for _, tc := range []struct {
			name, url  string
			env, rc    string // more environment, and ~/.curlrc
			ok         bool
			atA, atB   []string
			says, lack string // a failure's message has says and not lack
		}{
			{name: "to another server", url: a.URL + "/moved", ok: true, atA: []string{"/moved"}, atB: []string{"/file"}},
			{name: "by a path", url: a.URL + "/here", ok: true, atA: []string{"/here", "/file?sig=a%2Fb"}},
			{
				name: "cut", url: a.URL + "/moved-cut", ok: true,
				atA: []string{"/moved-cut", "/moved-cut bytes=4-"}, atB: []string{"/cut", "/cut bytes=4-"},
			},
			{name: "ten", url: a.URL + "/r1", ok: true, atA: ten},
			{name: "eleven", url: a.URL + "/r0", atA: repeat(5, append([]string{"/r0"}, ten[:10]...)...), says: "more than 10 redirects"},
			{name: "to http", url: a.URL + "/plain", atA: repeat(5, "/plain"), says: "isn't to https", lack: "sig="},
			{name: "to nowhere", url: a.URL + "/nowhere", atA: repeat(5, "/nowhere"), says: "status 302 with no address"},
			{name: "a signature stays out of messages", url: a.URL + "/user", atA: repeat(5, "/user"), atB: repeat(5, "/gone?sig=x as me"), says: "/gone", lack: "sig="},
			{name: "a path with a space", url: a.URL + "/d/space", ok: true, atA: []string{"/d/space", "/d/my%20file.tgz"}},
			{name: "spaces on another server", url: a.URL + "/space-to", ok: true, atA: []string{"/space-to"}, atB: []string{"/my%20big%20file.tgz?a=b%20c"}},
			{name: "brackets and braces", url: a.URL + "/glob", ok: true, atA: []string{"/glob", "/file?a[1-2]={b,c}"}},
			{name: "an escape's text", url: a.URL + "/escape", atA: repeat(5, "/escape"), atB: repeat(5, "/a%5C033%5B31mRED%5CcGONE"), says: `\033[31mRED\cGONE`, lack: "\x1b"},
			{name: "a control character in the address", url: "ftp://127.0.0.1:1/a\x1b[31mRED", says: "a[31mRED failed", lack: "\x1b"},

			{name: "an address with no scheme", url: "me:secret@" + at + "/x?sig=x", says: "no scheme", lack: "x?sig"},
			{name: "a name alone", url: "localhost", says: "no scheme"},
			{name: "an address with no host", url: "https:///me:secret@" + at + "/x", says: "isn't plain", lack: "secret"},
			{name: "a slash in a password", url: "https://me:se/cret@" + at + "/x", says: "isn't plain", lack: "cret@"},
			{name: "a redirect to an encoded host", url: a.URL + "/encoded", env: mirrors, ok: true, atA: []string{"/encoded"}, atB: []string{"/github/x"}},
			{name: "a slash in a password that starts as a port", url: "https://127.0.0.1:1/cret@h.example/x", says: "https://...@h.example/x failed", lack: "cret"},
			{name: "a slash first in a password", url: "https://127.0.0.1:/cret@h.example/x", says: "https://...@h.example/x failed", lack: "127.0.0.1"},
			{name: "a question mark in a password", url: "https://127.0.0.1:1?cret@h.example/x", says: "https://... failed", lack: "127.0.0.1"},
			{name: "an @ in a path and in its query", url: "https://127.0.0.1:1/a@cret?b@h.example/x", says: "https://... failed", lack: "cret"},
			{name: "a long redirect", url: a.URL + "/long", ok: true, atA: []string{"/long"}, atB: []string{"/" + strings.Repeat("x", 8000)}},
			{name: "too long a redirect", url: a.URL + "/too-long", atA: repeat(5, "/too-long"), says: "a redirect longer than 8192 characters"},
			{name: "a scheme only in its query", url: "me:secret@" + at + "/x?u=https://x", says: "no scheme", lack: "secret"},
			{name: "a login in ~/.curlrc", url: a.URL + "/moved", rc: "user = \"me:secret\"\nlocation-trusted\n", ok: true, atA: []string{"/moved as me"}, atB: []string{"/file"}},
			{name: "a login in the address", url: "https://me:secret@" + at + "/moved", ok: true, atA: []string{"/moved as me"}, atB: []string{"/file"}},
			{name: "a login on its own server", url: "https://me:secret@" + at + "/whole", ok: true, atA: []string{"/whole as me", "/file as me"}},

			{
				name: "mirrors, at every hop", url: "https://GitHub.example:443/latest", env: mirrors, rc: "user = \"me:secret\"\n", ok: true,
				atB: []string{"/github/latest", "/assets/x?sig=a%2Fb"},
			},
			{name: "a redirect to a mirror's host", url: a.URL + "/mirrored", env: mirrors, ok: true, atA: []string{"/mirrored"}, atB: []string{"/assets/x?sig=a%2Fb"}},
			{name: "a host that isn't in the table", url: a.URL + "/file", env: mirrors, ok: true, atA: []string{"/file"}},
			{name: "a login for a mirror's host", url: "https://me:secret@github.example/x", env: mirrors, says: "never goes to a mirror", lack: "secret"}, //nolint:gosec // G101: a made-up login
			{name: "a mirror at http", url: "https://github.example/x", env: "DEVVM_MIRRORS=github.example=http://" + at, says: "its mirror isn't"},
			{
				name: "cut, then a mirror at http", url: a.URL + "/cut-http", env: "DEVVM_MIRRORS=http.example=http://" + at,
				atA: []string{"/cut-http", "/cut-http bytes=4-"}, says: "its mirror isn't",
			},
			{
				name: "cut, then a login for a mirror's host", url: a.URL + "/cut-login", env: mirrors,
				atA: []string{"/cut-login", "/cut-login bytes=4-"}, says: "never goes to a mirror", lack: "secret",
			},
			{name: "a table that can't be read", url: a.URL + "/file", env: "DEVVM_MIRRORS=\ngithub.example=ftp://me:secret@x", says: "line 2 of DEVVM_MIRRORS", lack: "secret"}, //nolint:gosec // G101: a made-up login
		} {
			t.Run(tc.name+" in "+f.sh[0], func(t *testing.T) {
				f.env = append(slices.Clone(env), tc.env)
				must(t, os.WriteFile(filepath.Join(f.home, ".curlrc"), []byte(tc.rc), 0o600))
				out := filepath.Join(t.TempDir(), "f")
				msgs, err := f.run(t, tc.url, sum256(hopFile), out)
				if (err == nil) != tc.ok || !strings.Contains(msgs, tc.says) || (tc.lack != "" && strings.Contains(msgs, tc.lack)) {
					t.Errorf("%v, want success %v, saying %q and not %q:\n%s", err, tc.ok, tc.says, tc.lack, msgs)
				}
				if _, err := os.Stat(out); (err == nil) != tc.ok {
					t.Errorf("its file: %v", err)
				}
				if got := a.log(); !slices.Equal(got, tc.atA) {
					t.Errorf("the first server got %q, want %q\n%s", got, tc.atA, msgs)
				}
				if got := b.log(); !slices.Equal(got, tc.atB) {
					t.Errorf("the other got %q, want %q\n%s", got, tc.atB, msgs)
				}
			})
		}
	}
}

// devvm-fetch refuses an address whose host or port isn't written plainly,
// without showing it, as curl could read another host in it, and a line of
// DEVVM_MIRRORS that isn't host=address. It runs in a UTF-8 locale, where
// macOS's bash has other letters than ASCII's between a and z.
func TestDevvmFetchURLRefused(t *testing.T) {
	for _, f := range fetchers(t) {
		f.env = []string{"DEVVM_MIRRORS=github.com=https://mirror.example", "LC_ALL=en_US.UTF-8"}
		for _, in := range []string{"github.com/x", "https:/github.com/x", "localhost", "://github.com/x", "me:secret@github.com/x?u=https://x"} {
			if msgs, err := f.run(t, "--url", in); err == nil || !strings.Contains(msgs, "no scheme") || strings.Contains(msgs, "github") {
				t.Errorf("%s: --url %s: %v, %q", f.sh[0], in, err, msgs)
			}
		}
		for _, in := range []string{
			"https:///github.com/x", "https://github%2ecom/x", "https://g\u0131thub.com/x", "https://github.com:4x/x", "https://a:b:1/x", "https://::1/x",
			"https://githu\uff42.com/x", "https://[::1]80/x", "https://[::1]x/x", "https://[]/x", "https://[::1/x", "https://[a b]/x", "ftp:///me:secret@github.com/x", "https://me:secret@/x",
		} {
			if msgs, err := f.run(t, "--url", in); err == nil || !strings.Contains(msgs, "isn't plain") || strings.Contains(msgs, "github") {
				t.Errorf("%s: --url %s: %v, %q", f.sh[0], in, err, msgs)
			}
		}
		for _, line := range []string{"github.com", "=https://x", "a=ftp://x?=http://y", "a,http://x", "a=http://", "a=x"} {
			f.env = []string{"DEVVM_MIRRORS=" + line}
			if msgs, err := f.run(t, "--url", "https://example.net/x"); err == nil || !strings.Contains(msgs, "line 1 of DEVVM_MIRRORS") {
				t.Errorf("%s: with the line %s: %v, %q", f.sh[0], line, err, msgs)
			}
		}
	}
}

// devvm-fetch --url is where a URL is downloaded from, by the rules of
// devvm's own downloads (internal/fetch's TestMirrorAt): a host of
// DEVVM_MIRRORS, in any case, with a dot at its end or a port, has its
// scheme and host replaced by its mirror's address, and any other URL stays.
func TestDevvmFetchURL(t *testing.T) {
	table := "DEVVM_MIRRORS=github.com=https://mirror.example/repository/github/\n" +
		"snapshot.ubuntu.com=http://10.0.0.5:8081\ndeep.example=https://mirror.example/a%2Fb"
	for _, f := range fetchers(t) {
		for in, want := range map[string]string{
			"https://github.com/devvmhq/base":                "https://mirror.example/repository/github/devvmhq/base",
			"https://GitHub.com./x":                          "https://mirror.example/repository/github/x",
			"https://github.com:443/x":                       "https://mirror.example/repository/github/x",
			"http://github.com/x?a=1&b=%2F":                  "https://mirror.example/repository/github/x?a=1&b=%2F",
			"https://github.com/a%2Fb/c%20d":                 "https://mirror.example/repository/github/a%2Fb/c%20d",
			"https://github.com":                             "https://mirror.example/repository/github",
			"https://snapshot.ubuntu.com/ubuntu/":            "http://10.0.0.5:8081/ubuntu/",
			"https://deep.example/x":                         "https://mirror.example/a%2Fb/x",
			"https://api.github.com/x":                       "",
			"https://release-assets.githubusercontent.com/x": "",
			"https://a_b.example/@scope/x":                   "",
			"https://github.com.example.net/x":               "",
			"https://mirror.example/repository":              "",
			"file:///tmp/x":                                  "",
			"https://example.net/?u=github.com":              "",
			"https://example.net/github.com":                 "",
			"https://user@example.net#github.com/":           "",
			"https://[::1]:8080/x":                           "",
			"https://[fe80::1%25eth0]/x":                     "",
			"ftp://github.com/x":                             "",
			`https://github.com\@example.net/x`:              "",
		} {
			for _, env := range []string{table, "DEVVM_MIRRORS=", "A=b"} {
				want := want
				if want == "" || env != table {
					want = in
				}
				f.env = []string{env}
				if got, err := f.run(t, "--url", in); err != nil || got != want+"\n" {
					t.Errorf("%s: --url %s = %q, %v, want %s", f.sh[0], in, got, err, want)
				}
			}
		}
	}
}
