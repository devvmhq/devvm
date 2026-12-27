//go:build e2e

package e2e

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/devvmhq/devvm/internal/msg"
)

// The lines that say a download of devvm's failed give their address, and
// nothing else does: a warning, a command's own arguments, curl's own error,
// or a server of the test's own on this machine.
func TestHarnessDownloadsIn(t *testing.T) {
	const snap = "https://snapshot.ubuntu.com/ubuntu/20261212T000000Z"
	const img = "https://cloud-images.ubuntu.com/releases/resolute"
	const service = "https://snapshot.ubuntu.com/ubuntu/"
	archive := "http://archive.ubuntu.com/ubuntu/"
	if runtime.GOARCH != "amd64" {
		archive = "http://ports.ubuntu.com/ubuntu-ports/"
	}
	for _, tc := range []struct {
		out  string
		want []string
	}{
		{"devvm-fetch: https://github.com/a/b.tar.gz failed 5 times, the last with curl's exit 7 from https://release-assets.githubusercontent.com/c\n", []string{"https://release-assets.githubusercontent.com/c"}},
		{"[layer] devvm-fetch: https://github.com/a failed 5 times, the last with status 302 with no address to go to, from https://github.com/a", []string{"https://github.com/a"}},
		{"devvm-fetch: https://github.com/a failed (curl's exit 7 from https://github.com/a); trying again from byte 0\n", nil},
		{"E: Failed to fetch http://user:pw@archive.ubuntu.com/ubuntu/pool/x.deb?sig=1  Could not connect\n", []string{"http://archive.ubuntu.com/ubuntu/pool/x.deb"}},
		{"W: Failed to fetch http://archive.ubuntu.com/ubuntu/dists/x/InRelease  Could not connect\n", nil},
		{"E: Failed to fetch file:/var/cache/x.deb  File not found\n", nil},
		{"devvm: " + msg.SnapshotUnreachable(snap).String(), []string{snap}},
		{msg.SnapshotUnreachable(snap).Names(), []string{snap}},
		{msg.UbuntuUnreachable(img+"/", "26.04").String(), []string{img + "/"}},
		{msg.UbuntuUnreachable(img+"/", "26.04").Names(), []string{img + "/"}},
		{msg.NoUbuntuImage("release-20261212", img, "26.04").String(), []string{img}},
		{msg.NoUbuntuImage("release-20261212", img, "26.04").Names(), []string{img}},
		{msg.UbuntuDownloadFailed("release-20261212", img).String(), []string{img}},
		{msg.UbuntuDownloadFailed("release-20261212", img).Names(), []string{img}},
		// base's own packages, whose error from apt names the pin's list.
		{"E: Failed to fetch mirror+file:/var/cache/devvm/packages/pin.mirrors/pool/main/t/tar/tar_1.35_amd64.deb  Unable to connect to 127.0.0.1:9:\ndevvm: " + msg.BuildSourcesUnreachable("build.sh", "devvm-img-0123").String(), []string{archive}},
		{msg.BuildSourcesUnreachable("build.sh", "devvm-img-0123").Names(), []string{archive}},
		{msg.BuildSnapshotUnreachable("build.sh", "devvm-img-0123").String(), []string{service}},
		{msg.BuildSnapshotUnreachable("build.sh", "devvm-img-0123").Names(), []string{service}},
		{msg.SnapshotListUnreachable("resolute/main/binary-amd64/Packages", "20261212T000000Z").String(), []string{archive, service}},
		{msg.SnapshotListUnreachable("resolute/main/binary-amd64/Packages", "20261212T000000Z").Names(), []string{archive, service}},
		{"+ curl -fsS https://github.com/a\ncurl: (7) Failed to connect to github.com port 443\n", nil},
		{msg.SnapshotUnreachable("http://127.0.0.1/x").String(), nil},
		{msg.SnapshotUnreachable("http://localhost/x").String(), nil},
		{msg.SnapshotUnreachable("https://mirror.example:8443/x").String(), nil},
	} {
		if got := downloadsIn(tc.out); !slices.Equal(got, tc.want) {
			t.Errorf("%q: %q, want %q", tc.out, got, tc.want)
		}
	}
}

// A check that fails with a download whose server is down for this machine
// too is still a failure, which names the server. The download can be a step
// before the check, but not one before another check, nor one of a command
// that succeeded, and a server that answers is never named.
func TestHarnessOutage(t *testing.T) {
	said := func(host string) string { return msg.SnapshotUnreachable("https://" + host + "/x").Text() }
	sh := func(s *S, text, exit string) {
		_, _ = s.Run(Cmd{Args: []string{"sh", "-c", "cat; exit " + exit}, Stdin: text + "\n"})
	}
	asked := []string{}
	down := map[string]bool{"https://down.example/x": true}
	r, out, _, ok := fixtureRun(t.Context(), t, t.TempDir(), 0, section{name: "a", run: func(s *S) {
		s.r.probe = func(_ context.Context, u string) error {
			asked = append(asked, u)
			if down[u] {
				return errors.New("connection refused")
			}
			return nil
		}
		sh(s, said("down.example"), "1")
		s.Check("a step before it", fails)
		s.Check("nothing of its own", fails)
		s.Check("its own", func() error { sh(s, said("down.example"), "1"); return fails() })
		s.Check("a server that answers", func() error { sh(s, said("up.example"), "1"); return fails() })
		s.Check("a command that succeeded", func() error { sh(s, said("down.example"), "0"); return fails() })
		s.Check("a check that passes", func() error { sh(s, said("down.example"), "1"); return nil })
	}})
	if ok || r.pass != 1 || r.fail != 5 || r.skipped != 0 {
		t.Errorf("passed %v: %d passed, %d failed, %d skipped", ok, r.pass, r.fail, r.skipped)
	}
	if want := []string{"https://down.example/x", "https://down.example/x", "https://up.example/x"}; !slices.Equal(asked, want) {
		t.Errorf("asked %q, want %q", asked, want)
	}
	has(t, out, "::error title=e2e upstream outage::a: down.example, in a step before it\n", "::error title=e2e upstream outage::a: down.example, in its own\n")
	if n := strings.Count(out, "upstream outage: down.example fails for this machine too: GET https://down.example/x: connection refused"); n != 2 {
		t.Errorf("%d outages, want 2:\n%s", n, out)
	}
}

// A failure asks for its last addresses, each once, however many it had.
func TestHarnessFailedDownloadsMax(t *testing.T) {
	var f failedDownloads
	for i := range 6 {
		f.read(fmt.Sprintf("E: Failed to fetch https://h%d.example/x  no\nE: Failed to fetch https://h%d.example/x  no\n", i, i))
	}
	if got, want := f.last(), []string{"https://h3.example/x", "https://h4.example/x", "https://h5.example/x"}; !slices.Equal(got, want) {
		t.Errorf("%q, want %q", got, want)
	}
	f.forget()
	if got := f.last(); len(got) != 0 {
		t.Errorf("%q once forgotten", got)
	}
}

// A server is down when it answers with an error of its own, not with any
// other status, and when the request never got an answer of its.
func TestHarnessProbe(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "bytes=0-0" {
			t.Errorf("asked for %q", r.Header.Get("Range"))
		}
		var code int
		_, _ = fmt.Sscanf(r.URL.Path, "/%d", &code)
		w.WriteHeader(code)
	}))
	for _, tc := range []struct {
		code int
		down bool
	}{{200, false}, {206, false}, {403, false}, {404, false}, {429, false}, {500, true}, {503, true}} {
		if err := probe(t.Context(), fmt.Sprintf("%s/%d", srv.URL, tc.code)); (err != nil) != tc.down {
			t.Errorf("%d: %v, want it down %v", tc.code, err, tc.down)
		}
	}
	srv.Close()
	if err := probe(t.Context(), srv.URL+"/200"); !errors.Is(err, syscall.ECONNREFUSED) {
		t.Errorf("a server that's gone: %v, want its refusal", err)
	}
	for name, tc := range map[string]struct {
		err  error
		down bool
	}{
		"no answer in time":         {context.DeadlineExceeded, true},
		"a connection cut":          {syscall.ECONNRESET, true},
		"an answer cut":             {io.ErrUnexpectedEOF, true},
		"no route":                  {syscall.EHOSTUNREACH, true},
		"a DNS server's failure":    {&net.DNSError{IsTemporary: true}, true},
		"a DNS server out of time":  {&net.DNSError{IsTimeout: true}, true},
		"a name that doesn't exist": {&net.DNSError{IsNotFound: true}, false},
		"a certificate":             {x509.UnknownAuthorityError{}, false},
		"the run's own end":         {context.Canceled, false},
		"too many open files":       {os.NewSyscallError("socket", syscall.EMFILE), false},
	} {
		if got := down(&url.Error{Op: "Get", URL: "https://x.example", Err: tc.err}); got != tc.down {
			t.Errorf("%s: down %v, want %v", name, got, tc.down)
		}
	}
}

// A run that's ending asks no server, as its own end would read as one's.
func TestHarnessOutageAtTheEnd(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	r := &runner{ctx: ctx, probe: func(context.Context, string) error { return errors.New("asked") }}
	var b strings.Builder
	r.out = newOutput(&b)
	r.downloads.read("E: Failed to fetch https://h.example/x  no\n")
	cancel()
	if r.outage("it"); b.Len() != 0 || len(r.findings) != 0 {
		t.Errorf("said %q", b.String())
	}
}
