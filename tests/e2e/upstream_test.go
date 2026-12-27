//go:build e2e

package e2e

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/devvmhq/devvm/internal/msg"
)

// A check fails when a download of devvm's does, whoever's fault that is, as
// a run that proved nothing mustn't pass. When the server it came from is
// down for this machine too, the failure says so and names it, so nobody
// looks for a bug of devvm's in it.

// failedDownloads is what the commands run since the previous check couldn't
// download: each address that a failed one's output says it asked.
type failedDownloads struct {
	mu   sync.Mutex
	urls []string
}

// failedDownloadsMax is the most addresses one check's failure asks for.
const failedDownloadsMax = 3

// read adds the addresses in out, the output of a command that failed.
func (f *failedDownloads) read(out string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, u := range downloadsIn(out) {
		if !slices.Contains(f.urls, u) {
			f.urls = append(f.urls, u)
		}
	}
}

func (f *failedDownloads) forget() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.urls = nil
}

// last is the newest addresses read, failedDownloadsMax at most.
func (f *failedDownloads) last() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.urls[max(0, len(f.urls)-failedDownloadsMax):])
}

// downloadFailures matches the lines that say a download of devvm's failed,
// each with its address: devvm-fetch's last word, apt's error (its warnings
// end no build), and devvm's messages that name one, as text and in names
// mode. A command that only names an address in its arguments matches none.
// The last three messages name none, as base's build gets its packages
// through a list of places, which is all that apt's own error names then:
// they're for Ubuntu's archive and its snapshot service.
func downloadFailures() []downloadFailure {
	fs := []downloadFailure{
		{re: regexp.MustCompile(`devvm-fetch: \S+ failed [0-9]+ times, the last with .* from (https?://\S+)`)},
		{re: regexp.MustCompile(`E: Failed to fetch (https?://\S+)`)},
	}
	const at, other = "URLGOESHERE", "VALUEGOESHERE"
	archive, snapshot := "http://archive.ubuntu.com/ubuntu/", "https://snapshot.ubuntu.com/ubuntu/"
	if runtime.GOARCH != "amd64" {
		archive = "http://ports.ubuntu.com/ubuntu-ports/"
	}
	for _, f := range []struct {
		m   msg.M
		ask []string
	}{
		{m: msg.NoUbuntuImage(other, at, other)},
		{m: msg.UbuntuUnreachable(at, other)},
		{m: msg.UbuntuDownloadFailed(other, at)},
		{m: msg.SnapshotUnreachable(at)},
		{msg.BuildSourcesUnreachable(other, other), []string{archive}},
		{msg.BuildSnapshotUnreachable(other, other), []string{snapshot}},
		{msg.SnapshotListUnreachable(other, other), []string{archive, snapshot}},
	} {
		for _, text := range []string{f.m.Text(), f.m.Names()} {
			re := strings.NewReplacer(at, `(https?://\S+)`, other, `\S+`).Replace(regexp.QuoteMeta(text))
			fs = append(fs, downloadFailure{regexp.MustCompile(re), f.ask})
		}
	}
	return fs
}

// downloadFailure is a line that says a download of devvm's failed: from the
// address its group matches, or without one, from the servers to ask.
type downloadFailure struct {
	re  *regexp.Regexp
	ask []string
}

// downloadsIn is the addresses out says a download of devvm's failed from,
// in order, without a user or a query. Only a server's name on its scheme's
// own port counts: a server of the test's own, on this machine, is never one
// that's down upstream.
func downloadsIn(out string) []string {
	fs := downloadFailures()
	var urls []string
	for line := range strings.Lines(out) {
		for _, f := range fs {
			m := f.re.FindStringSubmatch(line)
			if m == nil {
				continue
			}
			if len(m) == 1 {
				urls = append(urls, f.ask...)
				continue
			}
			u, err := url.Parse(m[1])
			if err != nil || u.Port() != "" || net.ParseIP(u.Hostname()) != nil || !strings.Contains(u.Hostname(), ".") {
				continue
			}
			u.User, u.RawQuery, u.Fragment = nil, "", ""
			urls = append(urls, u.String())
		}
	}
	return urls
}

// outage asks for each address that a command of the failed check title, or
// of the steps before it, couldn't download from, and names the servers that
// don't answer this machine either. It's a note on the failure, which stays
// one. A run that's ending asks nothing, as its own end would read as one.
func (r *runner) outage(title string) {
	if r.ctx.Err() != nil {
		return
	}
	ask := r.probe
	if ask == nil {
		ask = probe
	}
	for _, u := range r.downloads.last() {
		err := ask(r.ctx, u)
		if err == nil {
			continue
		}
		host := u
		if p, perr := url.Parse(u); perr == nil {
			host = p.Hostname()
		}
		r.out.line("        upstream outage: %s fails for this machine too: GET %s: %v", host, u, err)
		r.found(true, "upstream outage", host+", in "+title)
	}
}

// probeLimit is how long probe waits for an answer.
const probeLimit = 30 * time.Second

// probe asks for the first byte of u from this machine, outside devvm and
// any VM, and is why its server is down: none when it answers, whatever it
// answers but an error of its own (5xx), and none when what failed isn't the
// server's (down).
func probe(ctx context.Context, u string) error {
	ctx, cancel := context.WithTimeout(ctx, probeLimit)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil // an address no request can be made of is devvm's to get right
	}
	req.Header.Set("Range", "bytes=0-0")
	req.Close = true
	res, err := (&http.Client{}).Do(req)
	if err != nil {
		if !down(err) {
			return nil
		}
		if ue, ok := errors.AsType[*url.Error](err); ok {
			return ue.Err // without the address, which its caller says
		}
		return err
	}
	defer res.Body.Close()
	_, _ = io.CopyN(io.Discard, res.Body, 1)
	if res.StatusCode >= http.StatusInternalServerError {
		return fmt.Errorf("%s", res.Status)
	}
	return nil
}

// down is whether err, a request's, says the server or the way to it is
// down: no answer in time, a connection refused or cut, no route, or a DNS
// server's own failure. A name that doesn't exist, a certificate that
// doesn't check out and the run's own end aren't.
func down(err error) bool {
	if dns, ok := errors.AsType[*net.DNSError](err); ok {
		return !dns.IsNotFound
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	if ne, ok := errors.AsType[net.Error](err); ok && ne.Timeout() {
		return true
	}
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ENETUNREACH) || errors.Is(err, syscall.EHOSTUNREACH)
}
