package fetch

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/textproto"
	"net/url"
	"slices"
	"strings"
	"sync"
)

// Net is how a run's requests reach the network, which every client is
// made with: through the user's mirrors, config.toml's [mirrors]
// (settings.Net), or, for the zero Net, where each is asked. A client that
// may send a token or a login takes the zero Net, and one with mirrors
// sends nothing but a plain download to any of them (plain).
type Net struct{ m *mirrors }

// mirrors is a run's table of them, and which of its hosts the run's
// downloads used.
type mirrors struct {
	to   map[string]*url.URL      // by host, in norm's form
	norm func(host string) string // the one form a host is read in
	err  error                    // why the table can't be read

	mu    sync.Mutex
	asked bool
	used  map[string]bool
}

// ErrMirror is a request refused because of [mirrors]: one for a mirrored
// host that isn't a plain download, or any while the table can't be read.
// Trying again won't help.
var ErrMirror = errors.New("refused by [mirrors]")

// NewNet returns the Net of table, each host's mirror by the host's name
// in norm's form (proxy.NormHost's, as fetch imports nothing of devvm's):
// a URL on that host, whatever its port, has its scheme and host replaced
// by the mirror's address, which may have a path, and keeps its own path
// and query. An address that isn't one is an error. No host is the zero
// Net.
func NewNet(table map[string]string, norm func(host string) string) (Net, error) {
	if len(table) == 0 {
		return Net{}, nil
	}
	m := &mirrors{to: map[string]*url.URL{}, norm: norm, used: map[string]bool{}}
	for name, address := range table {
		u, err := url.Parse(strings.TrimRight(address, "/"))
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" ||
			u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
			return Net{}, fmt.Errorf("%s's mirror isn't an address", name)
		}
		m.to[name] = u
	}
	return Net{m}, nil
}

// BrokenNet is the Net of a table that can't be read, for err: each
// request fails with ErrMirror and err, rather than go where a mirror
// would have kept it from.
func BrokenNet(err error) Net { return Net{&mirrors{err: err}} }

// Err is why the table can't be read (BrokenNet), nil when it can.
func (n Net) Err() error {
	if n.m == nil {
		return nil
	}
	return n.m.err
}

// Table is each host of the table, in norm's form, with its mirror's
// address, for what devvm runs elsewhere that reaches the same hosts, a
// build's scripts: none for the zero Net, and Err for a table that can't be
// read.
func (n Net) Table() (map[string]string, error) {
	if n.m == nil {
		return nil, nil
	}
	if n.m.err != nil {
		return nil, n.m.err
	}
	out := make(map[string]string, len(n.m.to))
	for name, u := range n.m.to {
		out[name] = u.String()
	}
	return out, nil
}

// Unused are the hosts of the table that no request used, sorted, once
// the run made one: a host no download needed, or a typo. None while it
// made none.
func (n Net) Unused() []string {
	if n.m == nil {
		return nil
	}
	n.m.mu.Lock()
	defer n.m.mu.Unlock()
	if !n.m.asked {
		return nil
	}
	var out []string
	for _, name := range slices.Sorted(maps.Keys(n.m.to)) {
		if !n.m.used[name] {
			out = append(out, name)
		}
	}
	return out
}

// route sends req, a request a client that follows redirects as r says is
// about to make, to its host's mirror when it has one, changing its URL. A
// request that isn't a plain download is refused, and goes nowhere, when
// it would reach a mirror, through the table or by a redirect to the
// mirror's own address.
func (n Net) route(req *http.Request, r Redirects) error {
	if n.m == nil {
		return nil
	}
	if n.m.err != nil {
		return fmt.Errorf("%w: %w", ErrMirror, n.m.err)
	}
	name, to := n.m.find(req.URL)
	n.m.mu.Lock()
	n.m.asked = true
	if to != nil {
		n.m.used[name] = true
	}
	n.m.mu.Unlock()
	if to == nil && !n.is(req.URL) {
		return nil
	}
	if why := plain(req); why != "" {
		return fmt.Errorf("%w: a request with %s never goes to a mirror (%s)", ErrMirror, why, req.URL.Hostname())
	}
	if to == nil {
		return nil
	}
	if r == HTTPSOnly && to.Scheme != "https" {
		return fmt.Errorf("%w: to %s, %s's mirror", ErrRedirect, to.Scheme, name)
	}
	req.URL, req.Host = to, to.Host
	return nil
}

// find is u's host, in norm's form, and u at that host's mirror: nil when
// it has none.
func (m *mirrors) find(u *url.URL) (name string, to *url.URL) {
	if m.err != nil || u.Hostname() == "" {
		return "", nil
	}
	name = m.norm(u.Hostname())
	at, ok := m.to[name]
	if !ok {
		return "", nil
	}
	moved := *at
	// Both halves as they're written, so an escaped slash stays one.
	moved.RawPath = at.EscapedPath() + u.EscapedPath()
	moved.Path = at.Path + u.Path
	moved.RawQuery = u.RawQuery
	// Never sent, but shown looks there for an @, a redirect's mark included.
	moved.Fragment, moved.RawFragment = u.Fragment, u.RawFragment
	return name, &moved
}

// is reports whether u is at one of the mirrors, by its host and port.
func (n Net) is(u *url.URL) bool {
	if n.m == nil || n.m.err != nil {
		return false
	}
	server := func(u *url.URL) string {
		port := u.Port()
		if port == "" {
			port = map[string]string{"http": "80", "https": "443"}[u.Scheme]
		}
		return net.JoinHostPort(n.m.norm(u.Hostname()), port)
	}
	for _, at := range n.m.to {
		if server(at) == server(u) {
			return true
		}
	}
	return false
}

// plain is what makes req more than a plain download, which no mirror
// gets: another method than GET or HEAD, a body, a user in its address, or
// any header but those that say which bytes of the file it wants, and that
// they come as they are, such as Authorization or a cookie. "" for
// nothing. It allows what it knows rather than refusing what it knows, so
// a credential in a header of any name stops here.
func plain(req *http.Request) string {
	allowed := []string{"Accept-Encoding", "If-Range", "Range"}
	switch {
	case req.Method != http.MethodGet && req.Method != http.MethodHead && req.Method != "":
		return "the method " + req.Method
	case req.Body != nil && req.Body != http.NoBody:
		return "a body"
	case req.URL.User != nil:
		return "a user in its address"
	}
	for _, k := range slices.Sorted(maps.Keys(req.Header)) {
		if !slices.Contains(allowed, http.CanonicalHeaderKey(k)) {
			return "the header " + k
		}
	}
	return ""
}

// At is where a request for address goes first, as failures name it: the
// mirror's when its host has one (mirrored), and address itself otherwise.
func (c *Client) At(address string) (at string, mirrored bool) {
	if c == nil {
		return address, false
	}
	return c.net.at(address)
}

// at is Client.At's, for n.
func (n Net) at(address string) (at string, mirrored bool) {
	if n.m == nil {
		return address, false
	}
	u, err := url.Parse(address)
	if err != nil {
		return address, false
	}
	if _, to := n.m.find(u); to != nil {
		return to.String(), true
	}
	return address, false
}

// Route is the address that a program devvm runs on this machine, such as
// git, gets in place of address, as a client's request for it would go:
// its host's mirror, counted as used (Unused), or address itself. It fails
// with ErrMirror for a table that can't be read. The program's requests
// are the caller's to keep free of any login or key, as no client is
// there to refuse them (plain).
func (n Net) Route(address string) (string, error) {
	if err := n.Err(); err != nil {
		return "", fmt.Errorf("%w: %w", ErrMirror, err)
	}
	if n.m == nil {
		return address, nil
	}
	u, err := url.Parse(address)
	if err != nil {
		return "", err
	}
	name, to := n.m.find(u)
	n.m.mu.Lock()
	n.m.asked = true
	if to != nil {
		n.m.used[name] = true
	}
	n.m.mu.Unlock()
	if to == nil {
		return address, nil
	}
	return to.String(), nil
}

// Mirrored reports whether any request of the client's may go through a
// mirror, at first or by a redirect.
func (c *Client) Mirrored() bool { return c != nil && c.net.m != nil }

// MirrorLacks is the address at which a mirror answered that a file is
// gone (Gone), false for any other failure.
func MirrorLacks(err error) (at string, ok bool) {
	se, ok := errors.AsType[*StatusError](err)
	if !ok || !se.Mirrored || !Gone(err) {
		return "", false
	}
	return se.URL, true
}

// served is where resp, the answer a request for address ended at, came
// from, as failures name it: the last mirror on the way (mirrored), which
// may have sent the request on to storage of its own, and address itself
// when none was. A mirror asked first is named whole, as its address is
// the user's own, and one that a redirect led to, or that stands for an
// address a server gave (GetGiven), as Shown shows it.
func (c *Client) served(address string, resp *http.Response) (at string, mirrored bool) {
	for r := resp; r != nil && r.Request != nil; r = r.Request.Response { // each redirect back
		switch {
		case !c.net.is(r.Request.URL):
		case r.Request.Response == nil && !given(r.Request):
			return r.Request.URL.String(), true
		default:
			return shown(r.Request.URL), true
		}
	}
	return address, false
}

// statusError is resp, the answer a request for address ended at, as a
// StatusError, where it came from (served).
func (c *Client) statusError(address string, resp *http.Response) *StatusError {
	at, mirrored := c.served(address, resp)
	return &StatusError{URL: at, Code: resp.StatusCode, Status: resp.Status, Mirrored: mirrored}
}

// Shown is address, which a redirect may have given, as a message or the
// run log shows it: without its query, which may be signed, its user and
// its fragment. "another address" stands for one that can't be read.
func Shown(address string) string {
	u, err := url.Parse(address)
	if err != nil {
		return anotherAddress
	}
	return shown(u)
}

const anotherAddress = "another address"

// shown is Shown's, of u, which stays as it is. An address written wrong
// can hold its user elsewhere, so one with a scheme and no host, such as
// https:/me:secret@host/x, keeps its scheme alone, one whose scheme may be
// a user (shownScheme) is another address, and a path with an @, such as
// ///me:secret@host/x gives, starts at its last one. A password with a #
// or a ? puts the @ in the fragment or the query, and then no path is
// shown. What reads as a host is always shown, as it's where the request
// went.
func shown(u *url.URL) string {
	switch {
	case u.Scheme != "" && shownScheme(u) != u.Scheme:
		return anotherAddress
	case u.Scheme != "" && u.Host == "":
		return u.Scheme + ":"
	}
	s := url.URL{Scheme: u.Scheme, Host: u.Host}
	if lastAt(u.RawQuery) >= 0 || lastAt(u.EscapedFragment()) >= 0 {
		return s.String() + "/..."
	}
	path := u.EscapedPath()
	if at := lastAt(path); at >= 0 {
		return s.String() + "/..." + path[at:]
	}
	s.Path, s.RawPath = u.Path, u.RawPath
	return s.String()
}

// lastAt is where the last @ of part of an address starts, escaped or not,
// and -1 for none.
func lastAt(part string) int {
	return max(strings.LastIndex(part, "@"), strings.LastIndex(part, "%40"))
}

// marked reports whether the address before req, a redirect after via, had
// a user or an @ anywhere in it: req goes on with an @ as its fragment,
// which is never sent and has shown leave out its path, and so does every
// redirect after it, to any host. A server that writes a user and password
// into a path may send the client on to that path, by itself or at another
// host, without the @ that gave them away. So after an ordinary path with
// an @, the addresses that follow show their host alone too. The first
// address is the caller's own, but for one a server gave (GetGiven).
func marked(req *http.Request, via []*http.Request) bool {
	if len(via) == 1 && !given(req) {
		return false
	}
	from := via[len(via)-1].URL
	return from.User != nil || lastAt(from.EscapedPath()) >= 0 || lastAt(from.RawQuery) >= 0 || lastAt(from.EscapedFragment()) >= 0
}

// givenKey marks the context of a request for an address that a server
// gave (GetGiven).
type givenKey struct{}

// given reports whether req, or the request that a redirect led to it
// from, is for an address that a server gave.
func given(req *http.Request) bool { return req.Context().Value(givenKey{}) != nil }

// named is address, which a request with ctx asks for, as a failure names
// it: whole when it's the caller's own, and as Shown shows it when a server
// gave it (gave).
func named(ctx context.Context, address string) (name string, gave bool) {
	if ctx.Value(givenKey{}) != nil {
		return Shown(address), true
	}
	return address, false
}

// shownScheme is u's scheme as a failure names it: one that isn't of the
// kinds devvm asks for is "another scheme", as me:secret@host/x has the
// user where a scheme goes.
func shownScheme(u *url.URL) string {
	switch u.Scheme {
	case "https", "http", "file":
		return u.Scheme
	}
	return "another scheme"
}

// unsigned is err, the request req that failed, without what an address
// that a redirect or another answer gave (GetGiven) may hold of a secret
// (Shown). A redirect to what isn't an address is ErrRedirect in place of
// net/http's error, which quotes it whole, and so does its error for a
// header that isn't one, such as a Location with a control character.
// Nothing in that error says whether the server sent the header or a proxy
// did.
func unsigned(err error, req *http.Request) error {
	ue, ok := errors.AsType[*url.Error](err)
	if !ok {
		return err
	}
	if refused, ok := errors.AsType[*refusedError](ue.Err); ok {
		ue.URL = refused.to
		return err
	}
	if strings.HasPrefix(ue.Err.Error(), "failed to parse Location header") {
		ue.Err = fmt.Errorf("%w: to what isn't an address", ErrRedirect)
	} else if _, malformed := errors.AsType[textproto.ProtocolError](ue.Err); malformed {
		ue.Err = errors.New("the server, or a proxy on the way to it, sent a header that isn't one")
	}
	asked := req.URL
	u, perr := url.Parse(ue.URL)
	switch {
	case perr != nil && given(req):
		ue.URL = shown(asked)
	case perr != nil:
		ue.URL = asked.Redacted()
	case given(req) || u.User != nil || u.Opaque != "" || u.Fragment != "" || u.Host != asked.Host || u.EscapedPath() != asked.EscapedPath() || u.RawQuery != asked.RawQuery:
		ue.URL = shown(u)
	}
	return err
}

// at is At's address alone.
func (c *Client) at(address string) string {
	at, _ := c.At(address)
	return at
}
