// Package fetch is how devvm reaches the web: an HTTP client with a
// timeout and a redirect policy, retries of the failures that may pass,
// reads capped at a size, and downloads checked against their SHA-256.
// It is the standard library only.
package fetch

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// Client is the HTTP client devvm uses: other packages name this type, not
// net/http's. Only NewClient makes one that works, so every request has its
// timeout and its redirect policy; any other, such as &Client{}, fails
// every request with ErrNoClient.
type Client struct {
	hc  *http.Client
	t   *http.Transport
	net Net
	r   Redirects
}

// Redirects is the redirects a client follows.
type Redirects int

const (
	// HTTPSOnly follows redirects to https addresses only.
	HTTPSOnly Redirects = iota
	// SameScheme follows redirects on the first request's scheme only, so
	// a server can't send a client that reads file:// addresses to a file.
	SameScheme
)

// maxRedirects is how many redirects a client follows, as net/http's own
// client does.
const maxRedirects = 10

var (
	// ErrRedirect is a redirect refused: trying again won't help.
	ErrRedirect = errors.New("redirect refused")
	// ErrTooLarge is a body over its cap.
	ErrTooLarge = errors.New("too large")
	// ErrChecksum is a download whose SHA-256 isn't the one asked for.
	ErrChecksum = errors.New("the SHA-256 doesn't match")
	// ErrNoClient is a request on a Client that NewClient didn't make.
	ErrNoClient = errors.New("not a client NewClient made")
	// ErrProxy is a proxy its caller set (Transport's Proxy) that can't
	// be gone through, such as a company proxy whose password isn't
	// saved: trying again won't help.
	ErrProxy = errors.New("no proxy to go through")
	// errRequest is a request that can't be made, such as one for an
	// address that isn't one.
	errRequest = errors.New("no request")
)

// NewClient returns a client whose every request, its body included, takes
// at most timeout, following redirects as r says, on its own copy of
// net/http's default transport (environment proxies included), which a
// caller can change: config.toml's company proxy is its caller's to set
// (settings.CompanyProxy.Route), as fetch reads no settings. Each request,
// and each redirect, goes to its host's mirror when n has one. Only a
// client whose every download is checked against a signature or a SHA-256
// that no mirror chooses takes a Net with mirrors; any other takes the
// zero Net.
func NewClient(n Net, timeout time.Duration, r Redirects) *Client {
	t := &http.Transport{}
	if d, ok := http.DefaultTransport.(*http.Transport); ok {
		t = d.Clone()
	}
	c := &Client{t: t, net: n, r: r}
	c.hc = &http.Client{Transport: t, Timeout: timeout, CheckRedirect: c.redirect}
	return c
}

// Do sends req as net/http's Client.Do does, with the client's timeout and
// redirect policy, to its host's mirror when the client's Net has one. req
// itself stays as it is.
func (c *Client) Do(req *http.Request) (*http.Response, error) {
	if c == nil || c.hc == nil {
		return nil, ErrNoClient
	}
	if c.net.m != nil {
		req = req.Clone(req.Context())
		if err := c.net.route(req, c.r); err != nil {
			return nil, err
		}
	}
	resp, err := c.hc.Do(req)
	return resp, unsigned(err, req)
}

// Transport is the client's own transport, which a caller may change
// before its first request: a dialer, a proxy, another scheme. It is nil
// for a Client NewClient didn't make.
func (c *Client) Transport() *http.Transport {
	if c == nil {
		return nil
	}
	return c.t
}

// Trust makes the client's TLS connections trust roots instead of the
// system's roots, before its first request: nil keeps the system's.
func (c *Client) Trust(roots *x509.CertPool) {
	if c == nil || c.t == nil || roots == nil {
		return
	}
	if c.t.TLSClientConfig == nil {
		c.t.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	c.t.TLSClientConfig.RootCAs = roots
}

// redirect is what net/http asks before it follows req, a redirect after
// via: whether to (follow), once nothing that the addresses before it hold
// goes on with it but what marked says of them.
func (c *Client) redirect(req *http.Request, via []*http.Request) error {
	// net/http names the page before: a mirror's address is the user's
	// network's own, and one GitHub signed is good for anyone who has it.
	req.Header.Del("Referer")
	if marked(req, via) {
		req.URL.Fragment, req.URL.RawFragment = "@", ""
	}
	if err := c.follow(req, via); err != nil {
		return &refusedError{shown(req.URL), err}
	}
	return nil
}

// follow is the client's policy for req, a redirect after via, and sends
// one it follows to its host's mirror when it has one. The policy judges
// the address the server gave; the mirror's is the user's own choice, but
// an HTTPSOnly client takes no http:// one. A mirror on http:// may send a
// SameScheme client on to https, which is never a step down. An address
// with no host is refused, but for a file:// one, which has none.
func (c *Client) follow(req *http.Request, via []*http.Request) error {
	if len(via) >= maxRedirects {
		// net/http names the redirect as it was given, maybe with no host.
		return fmt.Errorf("%w: too many, the last from %s", ErrRedirect, shown(via[len(via)-1].URL))
	}
	from, to := via[len(via)-1].URL, req.URL.Scheme
	switch {
	case c.r == HTTPSOnly && to != "https":
		return fmt.Errorf("%w: to %s", ErrRedirect, shownScheme(req.URL))
	case c.r == SameScheme && to != from.Scheme && (to != "https" || from.Scheme != "http" || !c.net.is(from)):
		return fmt.Errorf("%w: from %s to %s", ErrRedirect, from.Scheme, shownScheme(req.URL))
	case to != "file" && req.URL.Hostname() == "":
		// net/http would fail it as a request to try again, and dial this
		// machine for one that has a port.
		return fmt.Errorf("%w: from %s to an address with no host", ErrRedirect, shown(from))
	}
	return c.net.route(req, c.r)
}

// refusedError is a redirect that the client refused, with its address as
// a failure may name it, as net/http names it as the server wrote it.
type refusedError struct {
	to  string
	err error
}

func (e *refusedError) Error() string { return e.err.Error() }
func (e *refusedError) Unwrap() error { return e.err }

// StatusError is an answer other than 200 OK.
type StatusError struct {
	// URL is what was asked for, or its address at the last mirror on the
	// way to the answer.
	URL    string
	Code   int
	Status string // the status line's text, such as "404 Not Found"
	// Mirrored is set when the answer came through one of the user's
	// mirrors, whether asked first or by a redirect.
	Mirrored bool
}

func (e *StatusError) Error() string { return e.URL + ": " + e.Status }

// TransientStatus reports whether an answer with this status code may be
// different when asked again: 408, 429 or a server error.
func TransientStatus(code int) bool {
	return code == http.StatusRequestTimeout || code == http.StatusTooManyRequests || code >= 500
}

// Transient reports whether a request that failed with err may succeed
// when tried again: one that got no answer or lost it partway, or got a
// status TransientStatus names. A refused redirect, a request that can't
// be made or that [mirrors] refuses, a client NewClient didn't make, a
// proxy that can't be gone through, a body over its cap, a SHA-256 that
// doesn't match, a download that can't be written and a server's
// certificate that can't be verified are not.
func Transient(err error) bool {
	if _, unverified := Unverified(err); unverified {
		return false
	}
	var se *StatusError
	switch {
	case err == nil:
		return false
	case errors.As(err, &se):
		return TransientStatus(se.Code)
	case errors.Is(err, ErrRedirect), errors.Is(err, errRequest), errors.Is(err, ErrNoClient),
		errors.Is(err, ErrProxy), errors.Is(err, ErrMirror), errors.Is(err, ErrTooLarge), errors.Is(err, ErrChecksum), errors.Is(err, ErrWrite):
		return false
	}
	return true
}

// The classes of failure callers say apart, each one that trying again
// can't mend: the only place devvm reads a certificate's error, so every
// download names the same cause for it.

// Gone reports whether a server says a download's file is gone for good
// (404, 410): a Resumable download's part is no use to a later run, and
// trying again gets the same answer.
func Gone(err error) bool {
	var se *StatusError
	return errors.As(err, &se) && (se.Code == http.StatusNotFound || se.Code == http.StatusGone)
}

// Untrusted reports whether err is a server's certificate that no CA this
// machine trusts signed, as on a network that inspects TLS whose CA it
// lacks: adding that CA mends it.
func Untrusted(err error) bool {
	return errors.As(err, new(x509.UnknownAuthorityError))
}

// BadCertificate reports whether err is a server's certificate that a CA
// this machine trusts signed but that's for another host, out of date or
// not valid yet: no CA mends it, as a wrong clock or another server
// answering for the host is the cause. Any other failure to verify a
// certificate, such as a weak signature or a CA's name constraints, is
// neither this nor Untrusted, and Unverified names it.
func BadCertificate(err error) bool {
	var invalid x509.CertificateInvalidError
	return errors.As(err, new(x509.HostnameError)) ||
		errors.As(err, &invalid) && invalid.Reason == x509.Expired
}

// Unverified reports whether err is any failure to verify a server's
// certificate, which trying again never mends, and returns why it failed,
// in Go's words: for a failure neither Untrusted nor BadCertificate is,
// the reason is the only cause to name. It holds every error those two
// do, wrapped in TLS's error or bare.
func Unverified(err error) (reason string, ok bool) {
	if err == nil {
		return "", false
	}
	if v, ok := errors.AsType[*tls.CertificateVerificationError](err); ok && v.Err != nil {
		return v.Err.Error(), true
	}
	if Untrusted(err) || BadCertificate(err) || errors.As(err, new(*tls.CertificateVerificationError)) {
		return err.Error(), true
	}
	return "", false
}

// Retry runs try until it succeeds, it fails and says not to try again,
// the context ends, or it has been tried again retries times. It waits
// delay before the first retry and twice as long before each one after.
// It returns try's last error, or the context's once it has ended.
func Retry(ctx context.Context, retries int, delay time.Duration, try func() (again bool, err error)) error {
	for n := 0; ; n++ {
		if err := ctx.Err(); err != nil { // file:// reads don't watch the context
			return err
		}
		again, err := try()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !again || n == retries {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
		delay *= 2
	}
}

// ReadCapped reads r to its end, failing with ErrTooLarge when it holds
// more than limit bytes.
func ReadCapped(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%w: more than %d bytes", ErrTooLarge, limit)
	}
	return data, nil
}

// Open GETs url and returns the body of a 200 OK answer, which the caller
// closes; any other answer is a *StatusError.
func Open(ctx context.Context, c *Client, url string) (io.ReadCloser, error) {
	body, _, err := open(ctx, c, url)
	return body, err
}

// open is Open, with where the answer came from (served).
func open(ctx context.Context, c *Client, url string) (body io.ReadCloser, at string, err error) {
	name, gave := named(ctx, url)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		if gave { // net/url's error quotes the address
			return nil, "", fmt.Errorf("%w: for %s", errRequest, name)
		}
		return nil, "", fmt.Errorf("%w: %w", errRequest, err)
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, "", err
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, "", c.statusError(name, resp)
	}
	at, _ = c.served(name, resp)
	return resp.Body, at, nil
}

// Resolve returns the address a HEAD of url ends at once the client has
// followed its redirects, as GitHub's releases/latest goes to its newest
// release's page, when the answer there is 200 OK; any other answer is a
// *StatusError. A server gave that address, so a message shows it as Shown
// does, which needs it whole, its fragment included (marked).
func Resolve(ctx context.Context, c *Client, url string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, url, http.NoBody)
	if err != nil {
		return "", fmt.Errorf("%w: %w", errRequest, err)
	}
	resp, err := c.Do(req)
	if err != nil {
		return "", err
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", c.statusError(url, resp)
	}
	return resp.Request.URL.String(), nil
}

// Get returns the body of a 200 OK answer to a GET of url, failing with
// ErrTooLarge when it's more than limit bytes.
func Get(ctx context.Context, c *Client, url string, limit int64) ([]byte, error) {
	data, _, err := GetFrom(ctx, c, url, limit)
	return data, err
}

// GetGiven is Get of an address that a server gave, such as a registry's
// token service, rather than the caller: it may hold a user, a password or
// a signature, so every failure names it as Shown shows it.
func GetGiven(ctx context.Context, c *Client, url string, limit int64) ([]byte, error) {
	return Get(context.WithValue(ctx, givenKey{}, true), c, url, limit)
}

// GetFrom is Get, with where the body came from, for a failure to name
// when its caller refuses what it holds: the last mirror on the way, or
// url itself.
func GetFrom(ctx context.Context, c *Client, url string, limit int64) (data []byte, at string, err error) {
	body, at, err := open(ctx, c, url)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = body.Close() }()
	data, err = ReadCapped(body, limit)
	if err != nil {
		return nil, "", fmt.Errorf("%s: %w", at, err)
	}
	return data, at, nil
}

// Download writes the body of a GET of url to path, mode 600, and keeps
// it only when its SHA-256 is sum (hex): one that isn't fails with
// ErrChecksum, before anything can use it, and one over limit bytes with
// ErrTooLarge, before it fills the disk. On any failure nothing is left
// at path.
func Download(ctx context.Context, c *Client, url, path, sum string, limit int64) (err error) {
	body, at, err := open(ctx, c, url)
	if err != nil {
		return err
	}
	defer func() { _ = body.Close() }()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600) //nolint:forbidigo,gosec // the caller's own path, a download streamed into it, removed on any failure
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = os.Remove(path)
		}
	}()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(body, limit+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if n > limit {
		return fmt.Errorf("%s: %w: more than %d bytes", at, ErrTooLarge, limit)
	}
	if got := hex.EncodeToString(h.Sum(nil)); sum == "" || !strings.EqualFold(got, sum) {
		return fmt.Errorf("%s: %w: %s", at, ErrChecksum, got)
	}
	return nil
}
