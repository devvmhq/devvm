package proxy

// The broker: devvm _proxy, which keeps what only the host should do, unconfined, and runs the
// child, devvm _proxy-child, which reads the VM's network and can be confined (child.go). The
// broker reads the config, looks up the company proxy's password, reads the CAs' files, listens on
// the VM's proxy port, relays the VM's SSH agent, and starts the child with the listener and one
// end of a socketpair, over which it answers the child's questions (wire.go): a binding's value
// (IO.Secret), a watched file's bytes, a connection to a link's socket, a login's token exchange
// (IO.Capture), a name's addresses and a connection to an address its own floor allows or to the
// company proxy (dial.go). Each names something in the broker's own config, one VM's, which the broker finds
// in its own reads, so a child that a VM took over can't reach another VM's binding, any other
// secret or any file. The two end together, and neither starts the other again.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/devvmhq/devvm/internal/daemon"
	"github.com/devvmhq/devvm/internal/redact"
)

// hostSide is what the child asks the broker for: the broker itself, in the same process (a
// test's), or brokerClient, over the socketpair.
type hostSide interface {
	// value is the value of the binding of key, and when the broker looked it up.
	value(ctx context.Context, key valueKey) (redact.Secret, time.Time, error)
	// file is the nth of the start's watched files, as the broker read it.
	file(n int) (fileRead, error)
	// link is a connection to the socket of the VM's link that host and port name.
	link(ctx context.Context, host string, port int) (net.Conn, error)
	// token exchanges a captured token request (exchanger.exchange).
	token(ctx context.Context, r tokenRequest) (tokenReply, error)
	// lookup is the addresses of name, a host name with its trailing dot (dial.go).
	lookup(ctx context.Context, name string) ([]netip.Addr, error)
	// dial is a TCP connection to an address that the broker's own floor allows.
	dial(ctx context.Context, ap netip.AddrPort) (net.Conn, error)
	// dialProxy is a TCP connection to the company proxy which names (viaHTTPS, viaHTTP).
	dialProxy(ctx context.Context, which string) (net.Conn, error)
}

// broker is the broker's side of a VM's proxy: what its config gave it and what it keeps for the
// child's questions.
type broker struct {
	cfg     Config
	log     *log.Logger
	lookups *lookups
	links   links // the broker's own read of the links' list; file "": none
	files   []watchedFile
	tokens  *exchanger
	// net is the broker's own egress, which looks up the child's names and opens its connections
	// (dial.go): its own read of the VM's policy and of the host's addresses.
	net *egress
	// start is what the child runs with, but its Exe, which the broker's process sets.
	start childStart
	// failed counts the lines of the child's failed lookups and connections (logFailed).
	failed perMinute
	// caps is how many of each request type serveChild answers at once; nil is requestCaps, and
	// tests set smaller ones.
	caps map[string]int
}

// watchedFiles are c's files that change while the proxy runs, in the order the child names them:
// its policy files, those whose denies alone apply, the bindings file and the links' list.
func watchedFiles(c Config) []watchedFile {
	var out []watchedFile
	for _, p := range c.Policies {
		out = append(out, watchedFile{watchPolicy, p})
	}
	for _, p := range c.DenyPolicies {
		out = append(out, watchedFile{watchDeny, p})
	}
	if c.Secrets != "" {
		out = append(out, watchedFile{watchBindings, c.Secrets})
	}
	if c.Links != "" {
		out = append(out, watchedFile{watchLinks, c.Links})
	}
	return out
}

// newBroker is the broker of c, logging to l, its values from std.Secret and its logins saved
// through std.Capture: it looks up the company proxy's password, when c names its secret, and
// reads the CAs' files and the user's CAs, while ctx lasts.
func newBroker(ctx context.Context, c Config, std IO, l *log.Logger) (*broker, error) {
	b := &broker{
		cfg: c, log: l, lookups: newLookups(c.Secrets, std.Secret, l), files: watchedFiles(c),
		tokens: &exchanger{vm: c.VM, list: c.Captures, c: std.Capture, log: l, route: direct},
	}
	// Without a company proxy, the broker's own requests go directly, never through one in
	// devvm's environment that the config doesn't name.
	b.lookups.route = direct
	if c.Links != "" {
		b.links = newLinks(c.Links, c.LinkSockets, c.VM, l, nil)
	}
	st := childStart{
		vm: c.VM, password: c.Password, builtin: c.BuiltinPolicies, files: b.files, open: c.Open,
		log: c.Log, proxyLog: c.ProxyLog, captures: c.Captures, upstreamCAs: c.UpstreamCAs,
		upstream: c.Upstream, upstreamUnresolved: c.UpstreamUnresolved, nixCache: c.NixCache,
		nixCacheMax: c.NixCacheMax, linkSockets: c.LinkSockets,
	}
	var err error
	if c.CA != "" {
		if st.ca, st.caKey, err = readCA(c.CA, c.CAKey); err != nil {
			return nil, err
		}
	}
	if c.CANext != "" {
		if st.caNext, st.caNextKey, err = readCA(c.CANext, c.CANextKey); err != nil {
			return nil, err
		}
	}
	if c.UpstreamCAs != "" {
		if b.lookups.roots, err = upstreamPool([]byte(c.UpstreamCAs)); err != nil {
			return nil, err
		}
		b.tokens.roots = b.lookups.roots
	}
	var ups upstreams
	if c.Upstream != nil {
		if st.upstreamPassword, err = upstreamPassword(ctx, c.Upstream.Secret, std.Secret); err != nil {
			return nil, err
		}
		if ups, err = newUpstreams(*c.Upstream, st.upstreamPassword); err != nil {
			return nil, err
		}
		b.lookups.route, b.tokens.route = ups.host, ups.host
	}
	if b.net, err = newBrokerNet(c, std.FS, ups, l); err != nil {
		return nil, err
	}
	b.start = st
	return b, nil
}

// look looks at the bindings file and the links' list, as the broker does at every value, link
// and token request, whatever the child asks: a binding or a link devvm took away is gone for the
// next request, and a change to the bindings file drops the values and the failures.
func (b *broker) look() {
	if b.lookups.file != nil {
		b.lookups.file.get()
	}
	if b.links.file != "" {
		b.links.list.get()
	}
}

func (b *broker) value(ctx context.Context, key valueKey) (redact.Secret, time.Time, error) {
	b.look()
	return b.lookups.value(ctx, key)
}

func (b *broker) file(n int) (fileRead, error) {
	if n < 0 || n >= len(b.files) {
		return fileRead{}, fmt.Errorf("watched file %d: %w", n, errNotFound)
	}
	if k := b.files[n].kind; k == watchPolicy || k == watchDeny {
		// The broker's own copy, which judges the child's connections, first: never older than
		// what the child gets, as a policy file that can't be read keeps its last rules.
		b.net.pol.all()
	}
	return b.files[n].read()
}

// errNotLink refuses a link request for a host and port that are none of the VM's links.
var errNotLink = fmt.Errorf("not one of this VM's links: %w", errNotFound)

func (b *broker) link(ctx context.Context, host string, port int) (net.Conn, error) {
	b.look()
	if b.links.file == "" {
		return nil, errNotLink
	}
	e, ok := b.links.find(host, port)
	if !ok {
		return nil, errNotLink
	}
	return b.links.dial(ctx, host, port, e)
}

func (b *broker) token(ctx context.Context, r tokenRequest) (tokenReply, error) {
	b.look()
	if b.tokens.c == nil {
		return tokenReply{}, fmt.Errorf("no token endpoints: %w", errNotFound)
	}
	return b.tokens.exchange(ctx, r)
}

// requestCaps are the broker's caps on the child's requests at once, by type: one value, as
// lookups go one at a time, captureReads token exchanges, 4 files, and a link session's own cap
// on a client's connections. A request past its type's cap gets an error, which a child that
// keeps the same caps never gets.
func requestCaps() map[string]int {
	return map[string]int{
		frameValue: 1, frameToken: captureReads, frameFile: 4, frameLink: linkConnsMax,
		frameLookup: lookupsMax, frameDial: dialsMax,
	}
}

// cancellable reports whether a request of type typ ends when the child cancels it: a lookup or a
// dial, whose answer nothing keeps for a later request.
func cancellable(typ string) bool { return typ == frameLookup || typ == frameDial }

// running are the child's cancellable requests under way, by their ID: each one's cancel.
type running struct {
	mu sync.Mutex
	m  map[uint64]*context.CancelFunc
}

// start is ctx for the request id, which the child's cancel of id ends, and done, which forgets
// it once the request is answered.
func (r *running) start(ctx context.Context, id uint64) (context.Context, func()) {
	ctx, cancel := context.WithCancel(ctx)
	c := &cancel
	r.mu.Lock()
	r.m[id] = c
	r.mu.Unlock()
	return ctx, func() {
		r.mu.Lock()
		if r.m[id] == c {
			delete(r.m, id)
		}
		r.mu.Unlock()
		cancel()
	}
}

// cancel ends the request id, if it's under way.
func (r *running) cancel(id uint64) {
	r.mu.Lock()
	c := r.m[id]
	delete(r.m, id)
	r.mu.Unlock()
	if c != nil {
		(*c)()
	}
}

// handedOver is what the broker keeps of each descriptor it handed the child: a copy of its own,
// and the slot of the request it answered, in the order the frames went on the socket, until the
// child says it has it (received). On macOS, a socket in flight whose every reference is in
// messages, as one whose sender has closed its own copy is, is taken by the kernel's collector of
// descriptors in flight for unreachable, which runs whenever any unix socket on the Mac is freed,
// and has its reading side shut (design.md, Things learned). So a copy stays open until the child
// has its own. The slot is held as long, so a child that never says so holds no more of the
// broker's descriptors than the caps.
//
// The copy is a descriptor of its own (heldCopy), never the number the frame passes: a send that
// waits for the socket passes that number again on each try, so if a received the child sent
// early closed it, the number could name whatever the broker opened next.
type handedOver struct {
	mu    sync.Mutex
	held  []heldFD
	ended bool
}

// heldFD is one descriptor the child hasn't said it has: its reply's ID, the broker's copy, and
// its request's slot to give back (free).
type heldFD struct {
	id   uint64
	cp   *os.File
	free func()
}

// heldCopy is a copy of fd for handedOver to hold, close-on-exec before any program can start
// (as socketpair makes its own), so no program the broker runs holds the connection.
func heldCopy(fd *os.File) (*os.File, error) {
	rc, err := fd.SyscallConn()
	if err != nil {
		return nil, err
	}
	var n int
	var derr error
	if err := rc.Control(func(raw uintptr) {
		syscall.ForkLock.RLock()
		defer syscall.ForkLock.RUnlock()
		if n, derr = syscall.Dup(int(raw)); derr == nil {
			syscall.CloseOnExec(n)
		}
	}); err != nil {
		return nil, err
	}
	if derr != nil {
		return nil, derr
	}
	return os.NewFile(uintptr(n), "held"), nil
}

// add keeps cp, the broker's copy of the reply id's descriptor, and its slot's free, until the
// child says it has it. Once the pair has ended (end) it keeps nothing and returns false: the
// caller closes cp and frees the slot.
func (h *handedOver) add(id uint64, cp *os.File, free func()) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ended {
		return false
	}
	h.held = append(h.held, heldFD{id, cp, free})
	return true
}

// drop takes cp back, the last copy added, whose frame didn't go: the caller closes it and frees
// its slot.
func (h *handedOver) drop(cp *os.File) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for i := len(h.held) - 1; i >= 0; i-- {
		if h.held[i].cp == cp {
			h.held = append(h.held[:i], h.held[i+1:]...)
			return
		}
	}
}

// received closes the oldest copy the broker holds and frees its slot, the child having said it
// has the reply id's descriptor. The child reads them in the order they went, so another ID, or
// none held, breaks the rules.
func (h *handedOver) received(id uint64) error {
	h.mu.Lock()
	if len(h.held) == 0 || h.held[0].id != id {
		h.mu.Unlock()
		return broke("a received for no descriptor the child was sent")
	}
	got := h.held[0]
	h.held[0] = heldFD{}
	h.held = h.held[1:]
	h.mu.Unlock()
	_ = got.cp.Close()
	got.free()
	return nil
}

// end closes every copy the broker still holds, as the pair ends, and keeps none after.
func (h *handedOver) end() {
	h.mu.Lock()
	held := h.held
	h.held, h.ended = nil, true
	h.mu.Unlock()
	for _, g := range held {
		_ = g.cp.Close()
		g.free()
	}
}

// linkConnsMax is how many link connections the child asks for at once: the link session's cap
// on a client's connections.
const linkConnsMax = 256

// serveChild answers the child's requests on fc, each in a goroutine of its own, until the child
// closes its end (io.EOF) or sends a frame that breaks the rules: one that isn't a request, a
// cancel or a received, a received for no descriptor it holds (handedOver), or one that carries a
// descriptor. ctx is the broker's life, which a request's lookup or exchange outlives no further
// than its own timeout; a lookup or a dial ends sooner when the child cancels it.
func (b *broker) serveChild(ctx context.Context, fc *frameConn) error {
	caps := b.caps
	if caps == nil {
		caps = requestCaps()
	}
	slots := map[string]chan struct{}{}
	for t, n := range caps {
		slots[t] = make(chan struct{}, n)
	}
	under := &running{m: map[uint64]*context.CancelFunc{}}
	handed := &handedOver{}
	defer handed.end()
	for {
		var f toBroker
		fd, err := fc.recv(&f)
		if fd != nil {
			_ = fd.Close()
			return broke("a descriptor from the child")
		}
		if err != nil {
			return err
		}
		if f.Type == frameCancel && f.fields() {
			under.cancel(f.ID)
			continue
		}
		if f.Type == frameReceived && f.fields() {
			if err := handed.received(f.ID); err != nil {
				return err
			}
			continue
		}
		slot, ok := slots[f.Type]
		if !ok || !f.fields() {
			return broke("a frame of type " + quoteType(f.Type) + " after ready")
		}
		select {
		case slot <- struct{}{}:
		default:
			_ = fc.send(toChild{Type: f.Type, ID: f.ID, Error: codeBusy}, nil)
			continue
		}
		rctx, done := ctx, func() {}
		if cancellable(f.Type) {
			rctx, done = under.start(ctx, f.ID)
		}
		go func() {
			defer done()
			b.answer(rctx, fc, handed, f, func() { <-slot })
		}()
	}
}

// quoteType is a frame's type as an error names it: one of the protocol's, or "another".
func quoteType(t string) string {
	switch t {
	case frameStart, frameReady, frameFailed, frameValue, frameFile, frameLink, frameToken, frameLookup, frameDial, frameCancel, frameReceived:
		return t
	}
	return "another"
}

// answer answers f, one of the child's requests, on fc, giving its slot back (free) once the reply
// has the socket to itself, just before it's written: the child gives its own slot back as the
// reply comes, and may send its next request at once, which then finds the broker's free, so a
// child that keeps the caps never gets busy. A reply that waits for the socket holds its slot,
// so a child that doesn't read holds no more of the broker's answers than the caps. A reply that
// carries a descriptor gives a copy of it and its slot to handed instead (sendReply).
func (b *broker) answer(ctx context.Context, fc *frameConn, handed *handedOver, f toBroker, free func()) {
	reply := toChild{Type: f.Type, ID: f.ID}
	var fd *os.File
	var err error
	switch f.Type {
	case frameValue:
		var v redact.Secret
		var at time.Time
		if v, at, err = b.value(ctx, valueKey{f.Value.Kind, f.Value.Agent, f.Value.Name}); err == nil {
			reply.Value = &wireValue{Value: v.Reveal(), At: at} //nolint:forbidigo // the value goes to the child, which puts it in its binding's header
		}
	case frameFile:
		var got fileRead
		if got, err = b.file(f.File.N); err == nil {
			reply.File = &wireFile{Data: got.data, MTime: got.st.mtime, Size: got.st.size, Ino: got.st.ino, Missing: got.missing}
		}
	case frameLink:
		fd, err = b.linkFile(ctx, f.Link.Host, f.Link.Port)
		if err == nil {
			reply.Link = &wireLink{FD: true}
		}
	case frameToken:
		var r tokenReply
		if r, err = b.token(ctx, tokenRequestOf(*f.Token)); err == nil {
			reply.Token = wireTokenReplyOf(r)
		}
	case frameLookup:
		var addrs []netip.Addr
		if addrs, err = b.lookup(ctx, f.Lookup.Name); err == nil {
			reply.Lookup = &wireLookup{Addrs: addrs}
		}
	case frameDial:
		fd, err = b.dialFile(ctx, *f.Dial)
		if err == nil {
			reply.Dial = &wireDial{FD: true}
		}
	}
	if err != nil {
		// The child gets a code alone: the error's text, such as a lookup's or an endpoint's,
		// stays in the broker's own log, but for a name's lookup that the resolver answered,
		// which the child logs as it needs, and a request the child cancelled.
		if dnsCode(err) == "" && ctx.Err() == nil {
			b.logFailed(f.Type, err)
		}
		reply = toChild{Type: f.Type, ID: f.ID, Error: errorCodeOf(err)}
		closeFile(fd)
		fd = nil
	}
	b.sendReply(fc, handed, reply, fd, free)
}

// sendReply sends reply on fc, with fd, its descriptor, when it isn't nil, which it closes once
// the frame is written or not: only this goroutine closes the number the frame passes. A reply
// without one gives its slot back (free) once it has the socket to itself. A reply with one gives
// handed a copy of it and its slot instead, as it's written, until the child says it has the
// descriptor; the child says so before it gives its own slot back, so it still never gets busy.
// A descriptor that didn't go, its frame not begun, is taken back, and the request refused
// (codeFailed), as is a reply too long to send (codeTooLong), so the child's request never waits
// on one that never comes.
func (b *broker) sendReply(fc *frameConn, handed *handedOver, reply toChild, fd *os.File, free func()) {
	free = sync.OnceFunc(free)
	defer closeFile(fd)
	locked := func() (undo func()) { free(); return nil }
	var cp *os.File
	kept, undone := false, false // handed has cp and the slot; the descriptor didn't go
	if fd != nil {
		var err error
		if cp, err = heldCopy(fd); err != nil {
			b.logFailed(reply.Type, err)
			reply, fd = toChild{Type: reply.Type, ID: reply.ID, Error: codeFailed}, nil
		} else {
			locked = func() (undo func()) {
				if kept = handed.add(reply.ID, cp, free); !kept {
					return nil
				}
				return func() { handed.drop(cp); kept, undone = false, true }
			}
		}
	}
	defer func() {
		if !kept {
			closeFile(cp)
			free()
		}
	}()
	serr := fc.sendThen(reply, fd, locked)
	if undone && serr != nil && !errors.Is(serr, net.ErrClosed) {
		// A child that keeps its end full makes each of these fail, so they're logged as its
		// failed connections are, at most failedLogMax a minute.
		b.logFailed(reply.Type, serr)
	}
	if errors.Is(serr, errFrameTooLong) || undone {
		code := codeTooLong
		if undone {
			code = codeFailed
		}
		serr = fc.sendThen(toChild{Type: reply.Type, ID: reply.ID, Error: code}, nil, func() func() { free(); return nil })
	}
	if serr != nil && !errors.Is(serr, net.ErrClosed) {
		b.log.Printf("the child's %s request: %v", reply.Type, serr)
	}
}

// failedLogMax is how many of the child's failed lookups and connections the broker's log names a
// minute, and failedCapped its line once it stops: the VM drives them, one for each address it
// asks for, as it drives the lookups it gives up on (abandonedLogMax).
const (
	failedLogMax = 20
	failedCapped = "more of the child's lookups and connections that failed this minute aren't logged"
)

// logFailed logs err, the failure of the child's request of type typ: a lookup's or a connection's
// at most failedLogMax a minute (perMinute), and any other's each time.
func (b *broker) logFailed(typ string, err error) {
	if typ == frameLookup || typ == frameDial {
		switch log, capped := b.failed.next(time.Now(), failedLogMax); {
		case capped:
			b.log.Printf("%s", failedCapped)
			return
		case !log:
			return
		}
	}
	b.log.Printf("the child's %s request: %v", typ, err)
}

// The codes of a request the broker refuses, which are all the child learns of why.
const (
	codeNotFound = "not_found" // nothing in the broker's config names it
	codeRefused  = "refused"   // a capture refused the token request or its reply, or the broker a lookup or a connection
	codeBusy     = "busy"      // past its type's cap at once
	codeTooLong  = "too_long"  // the reply wouldn't fit in a frame
	codeFailed   = "failed"    // anything else: a lookup, a connection, an endpoint
	// A name's lookup that the resolver answered so: no such host, a timeout, a temporary failure.
	codeNoSuchHost = "no_such_host"
	codeTimeout    = "timeout"
	codeTemporary  = "temporary"
)

// errNotFound is a request for something the broker's config doesn't name.
var errNotFound = errors.New("not in the broker's config")

// errorCodeOf is err's code for the child.
func errorCodeOf(err error) string {
	switch {
	case errors.Is(err, errNotFound):
		return codeNotFound
	case errors.Is(err, errCaptureRefused), errors.Is(err, errRefused):
		return codeRefused
	}
	if c := dnsCode(err); c != "" {
		return c
	}
	return codeFailed
}

// linkFile is a connection to the link host and port name, as a file to pass the child.
func (b *broker) linkFile(ctx context.Context, host string, port int) (*os.File, error) {
	c, err := b.link(ctx, host, port)
	if err != nil {
		return nil, err
	}
	defer func() { _ = c.Close() }()
	u, ok := c.(*net.UnixConn)
	if !ok {
		return nil, errors.New("a link's connection that isn't a socket")
	}
	return u.File()
}

// --- the broker's process ---

// startWait is how long after its own start the broker waits for the child to say it's ready:
// within devvm's 5 seconds for the proxy's status file, so a child that fails or hangs fails the
// start, which devvm reports (proxy_start_failed).
const startWait = 4 * time.Second

// stopWait is how long the broker waits for its child to end after SIGTERM, or past its own
// close's closeWait, before it kills it: within the 2 seconds devvm waits before its own SIGKILL.
const stopWait = time.Second

// childProc is the broker's child as the broker has it: daemon.Handle, or a test's.
type childProc interface {
	PID() int
	Done() <-chan struct{}
	Stop(wait time.Duration) bool
	Kill()
	Exit() string
	ExitCode() int
	ExitSignal() syscall.Signal
}

// pair is a started child and the broker's end of the socketpair to it, which the broker's life
// runs on.
type pair struct {
	fc    *frameConn
	child childProc
	// lifeline is closed once the VM's hostagent is gone; nil: none.
	lifeline <-chan struct{}
}

// errEndedEarly is the start's error for a child that ended before it answered.
var errEndedEarly = errors.New("the child ended as it started")

// handshake sends the child start, with the broker's executable's SHA-256 (exe) and how the
// broker started it (spawned), and waits until deadline for its answer: ready, of the protocol's
// version and the broker's executable, or failed. A child that answers anything else, or nothing
// in time, fails the start, and one that ended first fails it with errEndedEarly.
func (b *broker) handshake(p pair, exe string, spawned Confinement, deadline time.Time) (wireReady, error) {
	st := b.start
	st.exe, st.spawned = exe, spawned
	// A child that never reads its socket can't hold the broker past the start's deadline.
	_ = p.fc.c.SetWriteDeadline(deadline)
	err := p.fc.send(toChild{Type: frameStart, Start: st.wire()}, nil)
	_ = p.fc.c.SetWriteDeadline(time.Time{})
	if err != nil {
		// A child that ended before the start was sent closed its end.
		select {
		case <-p.child.Done():
			return wireReady{}, fmt.Errorf("%w (%s)", errEndedEarly, p.child.Exit())
		case <-time.After(time.Until(deadline)):
		}
		return wireReady{}, fmt.Errorf("the child's start: %w", err)
	}
	type answer struct {
		f   toBroker
		err error
	}
	got := make(chan answer, 1)
	go func() {
		var f toBroker
		fd, err := p.fc.recv(&f)
		if fd != nil {
			_ = fd.Close()
			err = broke("a descriptor from the child")
		}
		got <- answer{f, err}
	}()
	t := time.NewTimer(time.Until(deadline))
	defer t.Stop()
	// A child that ends closes its end, so its answer, or the end, always comes.
	var a answer
	select {
	case a = <-got:
	case <-t.C:
		return wireReady{}, fmt.Errorf("the child didn't say it's ready within %s", startWait)
	}
	switch {
	case socketEnded(a.err):
		select {
		case <-p.child.Done():
		case <-t.C:
		}
		return wireReady{}, fmt.Errorf("%w (%s)", errEndedEarly, p.child.Exit())
	case a.err != nil:
		return wireReady{}, fmt.Errorf("the child's answer: %w", a.err)
	case a.f.Type == frameFailed && a.f.fields():
		return wireReady{}, fmt.Errorf("the child failed: %s", a.f.Failed.Why)
	case a.f.Type != frameReady || !a.f.fields():
		return wireReady{}, broke("an answer to start that's neither ready nor failed")
	case a.f.Ready.Version != protocolVersion || a.f.Ready.Exe != exe:
		return wireReady{}, broke("a ready of another version or another build")
	}
	return *a.f.Ready, nil
}

// live runs the started pair until one of them ends, answering the child's requests: once the
// lifeline ends (the VM's hostagent is gone), the broker closes the socket, the child ends as it
// reads that, and the broker waits for it, killing it stopWait past its closeWait; once stop is
// closed (devvm stop's SIGTERM), the broker stops the child, SIGTERM and SIGKILL after stopWait;
// once the child ends, or its end of the socket does, the broker logs how; and once a frame breaks
// the rules, the broker stops the child and logs the rule, never the frame. It returns nil for the
// first two, the reason for the others.
func (b *broker) live(ctx context.Context, p pair, stop <-chan struct{}) error {
	served := make(chan error, 1)
	go func() { served <- b.serveChild(ctx, p.fc) }()
	select {
	case <-p.lifeline:
		// The socket closes, and the kill's timer starts, before anything is logged: the log's
		// lock is one the child shares, so no line may come first.
		_ = p.fc.close()
		t := time.NewTimer(closeWait + stopWait)
		defer t.Stop()
		killed := false
		select {
		case <-p.child.Done():
		case <-t.C:
			p.child.Kill()
			<-p.child.Done()
			killed = true
		}
		// Logged only once the child has ended, so no wait for the log's lock delays its kill.
		b.log.Printf("the VM's hostagent is gone; exiting")
		if killed {
			b.log.Printf("the child was still running %s after its socket closed; killed it", closeWait+stopWait)
		}
		return nil
	case <-stop:
		p.child.Stop(stopWait)
		_ = p.fc.close()
		return nil
	case <-p.child.Done():
		_ = p.fc.close()
		return fmt.Errorf("the child ended (%s)", p.child.Exit())
	case err := <-served:
		_ = p.fc.close()
		p.child.Stop(stopWait)
		if isRuleError(err) {
			return fmt.Errorf("the child broke the protocol: %w", err)
		}
		if socketEnded(err) {
			return fmt.Errorf("the child ended (%s)", p.child.Exit())
		}
		return fmt.Errorf("the child's socket: %w", err)
	}
}

// socketEnded reports whether err, a read of the socket to the child, is its end: EOF, or, as
// Linux says it when the child closed its end with frames it hadn't read, such as a child that
// ended as it started, ECONNRESET.
func socketEnded(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET)
}

// ChildPIDFile is the pid file of the child of the broker whose config is at config, beside it:
// run/proxy-child.pid for a VM's proxy, which the broker writes once the child is ready.
func ChildPIDFile(config string) string {
	return filepath.Join(filepath.Dir(config), "proxy-child.pid")
}

// ConfinedFile says how the child of the broker whose config is at config is confined, beside it:
// run/proxy.confined, which devvm doctor reads while the broker runs.
func ConfinedFile(config string) string {
	return filepath.Join(filepath.Dir(config), "proxy.confined")
}

// ChildCommand is the child's command, devvm's own: _proxy-child.
const ChildCommand = "_proxy-child"

// IsChild reports whether args, a process's arguments, its program first, are the child of the
// broker whose config is at config: _proxy-child -for config.
func IsChild(args []string, config string) bool {
	return daemon.HasFlag(args, ChildCommand, "-for", config)
}

// selfExe is the broker's own executable to run as the child: on Linux its own file, even once an
// upgrade replaced the file at its path, and elsewhere its path.
func selfExe() (string, error) {
	if runtime.GOOS == "linux" {
		return "/proc/self/exe", nil
	}
	return os.Executable()
}

// selfSum is the SHA-256 of this process's own executable, in hex (selfExe's file).
func selfSum() (string, error) {
	p, err := selfExe()
	if err != nil {
		return "", err
	}
	f, err := os.Open(p) //nolint:forbidigo,gosec // this process's own executable
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// childEnv is the child's whole environment, from env (devvm's): TZ, SSL_CERT_FILE and
// SSL_CERT_DIR when devvm has them, so it trusts the roots the broker does, and GODEBUG, with
// updatemaxprocs=0, so Go's runtime doesn't read its cgroup's CPU limit again as it runs. Nothing
// else: no token in the shell's environment, and not the status file's name.
func childEnv(env []string) []string {
	var out []string
	debug := "updatemaxprocs=0"
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		switch k {
		case "TZ", "SSL_CERT_FILE", "SSL_CERT_DIR":
			out = append(out, kv)
		case "GODEBUG":
			if v != "" {
				debug = v + "," + debug
			}
		}
	}
	return append(out, "GODEBUG="+debug)
}
