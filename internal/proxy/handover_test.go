package proxy

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"runtime"
	"strconv"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/devvmhq/devvm/internal/memnet"
	"github.com/devvmhq/devvm/internal/redact"
	"github.com/devvmhq/devvm/internal/skiptest"
)

// echoServer is a TCP server on loopback that echoes each connection, and a broker whose policy
// lets it connect there alone.
func echoServer(t *testing.T) (*broker, netip.AddrPort) {
	t.Helper()
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	must(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}()
		}
	}()
	ap := ln.Addr().(*net.TCPAddr).AddrPort()
	b, err := newBroker(t.Context(), Config{VM: "devvm-x", Password: redact.NewSecret("pw"), Policies: policyFiles(t, "127.0.0.1:"+strconv.Itoa(int(ap.Port()))+"\n")}, IO{}, quiet())
	must(t, err)
	return b, ap
}

// echoes reports whether conn, a connection to echoServer, carries bytes both ways.
func echoes(t *testing.T, conn net.Conn) bool {
	t.Helper()
	defer conn.Close()
	if _, err := conn.Write([]byte("ping")); err != nil {
		t.Fatalf("the connection's write: %v", err)
	}
	buf := make([]byte, 4)
	_, err := io.ReadFull(conn, buf)
	return err == nil && string(buf) == "ping"
}

// freeUnixSockets makes and frees unix sockets for d, as the other programs on a busy Mac do:
// each one freed runs the kernel's collector of descriptors in flight.
func freeUnixSockets(t *testing.T, d time.Duration) {
	t.Helper()
	for end := time.Now().Add(d); time.Now().Before(end); {
		fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
		must(t, err)
		_ = syscall.Close(fds[0])
		_ = syscall.Close(fds[1])
	}
}

// waitReadable waits until f's socket has bytes to read, peeking, so no descriptor is taken.
func waitReadable(t *testing.T, f *frameConn) {
	t.Helper()
	rc, err := f.c.(*net.UnixConn).SyscallConn()
	must(t, err)
	b := make([]byte, 1)
	for end := time.Now().Add(10 * time.Second); ; {
		if time.Now().After(end) {
			t.Fatal("nothing to read within 10 seconds")
		}
		var n int
		var perr error
		must(t, rc.Control(func(fd uintptr) {
			n, _, perr = syscall.Recvfrom(int(fd), b, syscall.MSG_PEEK|syscall.MSG_DONTWAIT)
		}))
		if n > 0 {
			return
		}
		if perr != nil && !errors.Is(perr, syscall.EAGAIN) {
			t.Fatalf("peeking at the socket: %v", perr)
		}
		time.Sleep(time.Millisecond)
	}
}

// A connection the broker hands over still reads once the kernel's collector of descriptors in
// flight has run while it waited to be read: on macOS, any unix socket freed on the Mac runs it,
// and it shuts the reading side of a socket in flight that nothing but the message holds, which
// is what the broker's own copy, held until the child says it has the connection, prevents
// (handedOver). The test frees unix sockets while each reply waits unread, as a busy Mac does,
// then reads it; without the broker's copy, about every one arrives with its reading side shut.
// It's the handover's one real-process test: it needs the kernel's collector, so it runs on the
// real clock, for a few tens of milliseconds a connection.
func TestHandOverSurvivesCollection(t *testing.T) {
	t.Parallel()
	b, ap := echoServer(t)
	bfc, cfc := pairOf(t)
	served := make(chan error, 1)
	go func() { served <- b.serveChild(t.Context(), bfc) }()
	for id := range uint64(3) {
		must(t, cfc.send(toBroker{Type: frameDial, ID: id + 1, Dial: &wireDialReq{Addr: ap.String()}}, nil))
		waitReadable(t, cfc)
		freeUnixSockets(t, 30*time.Millisecond)
		var r toChild
		fd, err := cfc.recv(&r)
		if err != nil || fd == nil || r.ID != id+1 || r.Dial == nil {
			t.Fatalf("the dial's reply: %+v, %v, %v", r, fd, err)
		}
		conn, err := net.FileConn(fd)
		_ = fd.Close()
		must(t, err)
		must(t, cfc.send(toBroker{Type: frameReceived, ID: r.ID}, nil))
		if !echoes(t, conn) {
			t.Errorf("connection %d arrived with its reading side shut", id+1)
		}
	}
	_ = cfc.close()
	if err := <-served; isRuleError(err) {
		t.Errorf("serveChild: %v", err)
	}
}

// wasClosed reports whether f was closed already.
func wasClosed(f *os.File) bool { return errors.Is(f.Close(), os.ErrClosed) }

// pipe is a file of its own: a pipe's reading end, its writing end closed.
func pipe(t *testing.T) *os.File {
	t.Helper()
	r, w, err := os.Pipe()
	must(t, err)
	_ = w.Close()
	return r
}

// The broker keeps each copy it holds, and its slot, until the child says it has its descriptor,
// in the order they went: another ID, or none held, breaks the rules; one whose frame didn't go
// is taken back; the pair's end closes what's left, and none is kept after.
func TestHandedOver(t *testing.T) {
	t.Parallel()
	var h handedOver
	freed := map[uint64]int{}
	free := func(id uint64) func() { return func() { freed[id]++ } }
	one, two, three, four := pipe(t), pipe(t), pipe(t), pipe(t)
	defer three.Close()
	defer four.Close()
	h.add(1, one, free(1))
	h.add(2, two, free(2))
	h.add(4, four, free(4))
	h.drop(four)
	if len(h.held) != 2 || freed[4] != 0 {
		t.Errorf("a copy taken back: held %+v, freed %v", h.held, freed)
	}
	if err := h.received(2); !isRuleError(err) {
		t.Errorf("a received out of order: %v", err)
	}
	if err := h.received(1); err != nil || freed[1] != 1 || !wasClosed(one) {
		t.Errorf("the first received: %v, freed %v", err, freed)
	}
	if freed[2] != 0 {
		t.Errorf("the second's slot came back before its received: %v", freed)
	}
	h.end()
	if freed[2] != 1 || !wasClosed(two) {
		t.Errorf("the pair's end: freed %v", freed)
	}
	if err := h.received(2); !isRuleError(err) {
		t.Errorf("a received for nothing held: %v", err)
	}
	if h.add(3, three, free(3)) || freed[3] != 0 || len(h.held) != 0 {
		t.Errorf("one given after the end: kept, or freed %v", freed)
	}
}

// fillSocket writes to f's socket until the other end's buffer is full, and returns how many
// bytes it wrote, which the other end reads before the frames.
func fillSocket(t *testing.T, f *frameConn) int {
	t.Helper()
	rc, err := f.c.(*net.UnixConn).SyscallConn()
	must(t, err)
	wrote := 0
	junk := make([]byte, 4096)
	must(t, rc.Write(func(fd uintptr) bool {
		for {
			n, err := syscall.Write(int(fd), junk)
			if n > 0 {
				wrote += n
			}
			if err != nil {
				return true
			}
		}
	}))
	return wrote
}

// A received that the child sends before it reads, while the reply's send waits for the socket,
// closes only the broker's copy: the frame still passes the dial's connection, never a descriptor
// that the broker opened after, which the number it passes would name had the received closed it.
// The send waits for room, and passes the number again each time it tries: Linux's own wait does,
// and on macOS, which refuses the descriptor at once (EMSGSIZE), writeRights's tries do, given
// all the time the test needs here.
func TestEarlyReceivedPassesItsOwnDescriptor(t *testing.T) {
	t.Parallel()
	b, ap := echoServer(t)
	bfc, cfc := pairOf(t)
	bfc.roomWait = time.Hour
	var h handedOver
	defer h.end()
	junk := fillSocket(t, bfc)
	answered := make(chan struct{})
	go func() {
		defer close(answered)
		b.answer(t.Context(), bfc, &h, toBroker{Type: frameDial, ID: 5, Dial: &wireDialReq{Addr: ap.String()}}, func() {})
	}()
	waitHeld(t, &h, 1)
	must(t, h.received(5))
	// What the broker opens next takes the lowest free numbers.
	for range 8 {
		f, err := os.Open(os.DevNull)
		must(t, err)
		t.Cleanup(func() { _ = f.Close() })
	}
	_, err := io.ReadFull(cfc.c, make([]byte, junk))
	must(t, err)
	var r toChild
	fd, err := cfc.recv(&r)
	if err != nil || fd == nil || r.ID != 5 {
		t.Fatalf("the reply: %+v, %v, %v", r, fd, err)
	}
	conn, err := net.FileConn(fd)
	_ = fd.Close()
	if err != nil {
		t.Fatalf("the descriptor that came isn't a connection: %v", err)
	}
	// Its reading side may be shut: with the copy closed early, macOS's collector can take it in
	// flight, which costs the child that lied its own connection and nothing else.
	if got := conn.RemoteAddr().String(); got != ap.String() {
		t.Errorf("the descriptor that came is connected to %s, not %s", got, ap)
	}
	_ = conn.Close()
	<-answered
}

// waitHeld waits until h holds n copies: the test's own timeout bounds it.
func waitHeld(t *testing.T, h *handedOver, n int) {
	t.Helper()
	for {
		h.mu.Lock()
		got := len(h.held)
		h.mu.Unlock()
		if got == n {
			return
		}
		time.Sleep(time.Millisecond)
	}
}

// On macOS, a reply whose descriptor finds no room within roomWait is refused instead, its copy
// taken back, so the child's request ends; Linux waits for room as long as it takes.
func TestDescriptorRoomRunsOut(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "darwin" {
		skiptest.Skip(t, skiptest.NotOS("darwin"), "only macOS refuses a descriptor for want of room")
	}
	b, ap := echoServer(t)
	bfc, cfc := pairOf(t)
	bfc.roomWait = 20 * time.Millisecond
	var h handedOver
	defer h.end()
	junk := fillSocket(t, bfc)
	answered, freed := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(answered)
		b.answer(t.Context(), bfc, &h, toBroker{Type: frameDial, ID: 5, Dial: &wireDialReq{Addr: ap.String()}}, func() { close(freed) })
	}()
	// A descriptor reply's place comes back only at its received, the pair's end, or, here, the
	// refusal, once its copy is taken back.
	<-freed
	h.mu.Lock()
	if len(h.held) != 0 {
		t.Errorf("a reply that didn't go: held %+v", h.held)
	}
	h.mu.Unlock()
	_, err := io.ReadFull(cfc.c, make([]byte, junk))
	must(t, err)
	var r toChild
	fd, err := cfc.recv(&r)
	closeFile(fd)
	if err != nil || fd != nil || r.ID != 5 || r.Error != codeFailed {
		t.Errorf("the reply: %+v, %v, %v", r, fd, err)
	}
	<-answered
}

// serveChild holds a dial's place until the child's received: a second dial past the cap before
// it is busy, and one after it isn't.
func TestReceivedGivesThePlaceBack(t *testing.T) {
	t.Parallel()
	b, ap := echoServer(t)
	b.caps = map[string]int{frameDial: 1}
	bfc, cfc := pairOf(t)
	served := make(chan error, 1)
	go func() { served <- b.serveChild(t.Context(), bfc) }()
	dial := func(id uint64) (toChild, *os.File) {
		t.Helper()
		must(t, cfc.send(toBroker{Type: frameDial, ID: id, Dial: &wireDialReq{Addr: ap.String()}}, nil))
		var r toChild
		fd, err := cfc.recv(&r)
		must(t, err)
		return r, fd
	}
	if r, fd := dial(1); fd == nil || r.Error != "" {
		t.Fatalf("the first dial: %+v", r)
	} else {
		_ = fd.Close()
	}
	if r, fd := dial(2); fd != nil || r.Error != codeBusy {
		closeFile(fd)
		t.Errorf("a dial past the cap before the received: %+v", r)
	}
	must(t, cfc.send(toBroker{Type: frameReceived, ID: 1}, nil))
	if r, fd := dial(3); fd == nil || r.Error != "" {
		t.Errorf("a dial after the received: %+v", r)
	} else {
		_ = fd.Close()
	}
	must(t, cfc.send(toBroker{Type: frameReceived, ID: 3}, nil))
	_ = cfc.close()
	if err := <-served; isRuleError(err) {
		t.Errorf("serveChild: %v", err)
	}
}

// cutConn is a connection whose writes fail after wrote bytes of each, and that says whether
// it was closed.
type cutConn struct {
	net.Conn
	wrote  int
	closed bool
}

func (c *cutConn) Write([]byte) (int, error) { return c.wrote, errors.New("cut") }
func (c *cutConn) Close() error              { c.closed = true; return nil }

// A frame whose write fails before a byte went calls its undo and leaves the connection; one cut
// short closes the connection, as the frames after it couldn't be read apart.
func TestSendThenCutFrame(t *testing.T) {
	t.Parallel()
	for _, wrote := range []int{0, 3} {
		c := &cutConn{wrote: wrote}
		undone := false
		err := newFrameConn(c).sendThen(toChild{Type: frameDial, ID: 1}, nil, func() func() { return func() { undone = true } })
		if err == nil || undone != (wrote == 0) || c.closed != (wrote > 0) {
			t.Errorf("%d bytes went: %v, undone %v, closed %v", wrote, err, undone, c.closed)
		}
	}
}

// A reply whose descriptor didn't go, its frame not begun, as over a connection that can't carry
// one, takes its copy back, gives its slot back, and refuses the request instead, so the child's
// request ends and the next received still matches.
func TestSendReplyTakesBackWhatDidntGo(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		b := testBroker(t)
		a, c := memnet.Pipe()
		bfc, cfc := newFrameConn(a), newFrameConn(c)
		var h handedOver
		defer h.end()
		fd := pipe(t)
		freed := false
		sent := make(chan struct{})
		go func() {
			defer close(sent)
			b.sendReply(bfc, &h, toChild{Type: frameDial, ID: 3, Dial: &wireDial{FD: true}}, fd, func() { freed = true })
		}()
		var r toChild
		got, err := cfc.recv(&r)
		<-sent
		if err != nil || got != nil || r.ID != 3 || r.Error != codeFailed {
			t.Errorf("the reply: %+v, %v, %v", r, got, err)
		}
		if !freed || len(h.held) != 0 || !wasClosed(fd) {
			t.Errorf("after: freed %v, held %+v", freed, h.held)
		}
	})
}

// answer gives a dial's connection and its slot to the broker's handedOver as it writes the
// reply, and an error's slot back at once; serveChild takes the child's received, and ends the
// pair on one for nothing it was sent.
func TestAnswerHoldsHandOver(t *testing.T) {
	t.Parallel()
	b, ap := echoServer(t)
	bfc, cfc := pairOf(t)
	var h handedOver
	defer h.end()
	freed := false
	b.answer(t.Context(), bfc, &h, toBroker{Type: frameDial, ID: 5, Dial: &wireDialReq{Addr: ap.String()}}, func() { freed = true })
	if freed || len(h.held) != 1 || h.held[0].id != 5 {
		t.Fatalf("after the reply: freed %v, held %+v", freed, h.held)
	}
	var r toChild
	fd, err := cfc.recv(&r)
	if err != nil || fd == nil {
		t.Fatalf("the reply: %+v, %v", r, err)
	}
	_ = fd.Close()
	must(t, h.received(5))
	if !freed {
		t.Error("the slot didn't come back with the received")
	}
	freed = false
	b.answer(t.Context(), bfc, &h, toBroker{Type: frameDial, ID: 6, Dial: &wireDialReq{Addr: "127.0.0.1:1"}}, func() { freed = true })
	if !freed || len(h.held) != 0 {
		t.Errorf("a refused dial: freed %v, held %+v", freed, h.held)
	}
	if fd, err := cfc.recv(&r); err != nil || fd != nil || r.Error == "" {
		t.Errorf("the refusal: %+v, %v, %v", r, fd, err)
	}

	sfc, kfc := pairOf(t)
	served := make(chan error, 1)
	go func() { served <- b.serveChild(t.Context(), sfc) }()
	must(t, kfc.send(toBroker{Type: frameReceived, ID: 9}, nil))
	if err := <-served; !isRuleError(err) {
		t.Errorf("a received for nothing sent: %v", err)
	}
}

// The child says it has each descriptor as it reads it, before the request it answers returns,
// and for a reply to a request it gave up on, which it closes, too.
func TestClientSaysReceived(t *testing.T) {
	t.Parallel()
	bfc, cfc := pairOf(t)
	client := newBrokerClient(cfc)
	read := make(chan error, 1)
	go func() { read <- client.read() }()
	descriptor := func() *os.File {
		fds, err := socketpair()
		must(t, err)
		_ = syscall.Close(fds[1])
		return os.NewFile(uintptr(fds[0]), "conn")
	}
	expect := func(typ string, id uint64) {
		t.Helper()
		var f toBroker
		fd, err := bfc.recv(&f)
		closeFile(fd)
		if err != nil || f.Type != typ || f.ID != id {
			t.Fatalf("expected %s %d: %+v, %v", typ, id, f, err)
		}
	}
	reply := func(id uint64) {
		t.Helper()
		fd := descriptor()
		defer fd.Close()
		must(t, bfc.send(toChild{Type: frameDial, ID: id, Dial: &wireDial{FD: true}}, fd))
	}

	dialed := make(chan error, 1)
	go func() {
		conn, err := client.dial(t.Context(), netip.MustParseAddrPort("192.0.2.1:443"))
		if conn != nil {
			_ = conn.Close()
		}
		dialed <- err
	}()
	expect(frameDial, 1)
	reply(1)
	expect(frameReceived, 1)
	if err := <-dialed; err != nil {
		t.Errorf("the dial: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		_, err := client.dial(ctx, netip.MustParseAddrPort("192.0.2.1:443"))
		dialed <- err
	}()
	expect(frameDial, 2)
	cancel()
	expect(frameCancel, 2)
	if err := <-dialed; !errors.Is(err, errGaveUp) {
		t.Errorf("a dial given up on: %v", err)
	}
	reply(2)
	expect(frameReceived, 2)

	// A reply that says it carries a descriptor and brought none is still received: the broker
	// holds a copy for each reply that says so.
	go func() {
		_, err := client.dial(t.Context(), netip.MustParseAddrPort("192.0.2.1:443"))
		dialed <- err
	}()
	expect(frameDial, 3)
	must(t, bfc.send(toChild{Type: frameDial, ID: 3, Dial: &wireDial{FD: true}}, nil))
	expect(frameReceived, 3)
	if err := <-dialed; err == nil {
		t.Error("a dial whose connection didn't come: no error")
	}

	_ = bfc.close()
	if err := <-read; isRuleError(err) {
		t.Errorf("the client's read: %v", err)
	}
}
