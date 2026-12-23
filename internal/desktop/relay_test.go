package desktop

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/leaktest"
)

func TestNewPassword(t *testing.T) {
	seen := map[string]bool{}
	for range 50 {
		p, err := NewPassword()
		if err != nil {
			t.Fatal(err)
		}
		if !ValidPassword(p) {
			t.Fatalf("NewPassword() = %q, not valid", p)
		}
		seen[p] = true
	}
	if len(seen) < 50 {
		t.Errorf("50 passwords, %d different", len(seen))
	}
	for _, bad := range []string{"", "abcdefg", "abcdefghj", "abcdefg0", "ABCDEFGH", "abcd efg"} {
		if ValidPassword(bad) {
			t.Errorf("ValidPassword(%q) = true", bad)
		}
	}
}

func TestResponse(t *testing.T) {
	ch := bytes.Repeat([]byte{7}, 16)
	a, err := Response("abcdefgh", ch)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := Response("abcdefgj", ch)
	// Only the first 8 characters count, as VNC has it.
	c, _ := Response("abcdefghxyz", ch)
	if len(a) != 16 || bytes.Equal(a, b) || !bytes.Equal(a, c) {
		t.Errorf("Response: %x %x %x", a, b, c)
	}
	if _, err := Response("x", ch[:8]); err == nil {
		t.Error("an 8-byte challenge: no error")
	}
}

// fakeVM is the VM's server: no authentication, then a ServerInit
// ("INIT"), then everything it reads goes to got.
type fakeVM struct {
	types []byte // the security types it offers; None without
	got   bytes.Buffer
	dials atomic.Int32
	done  chan struct{}
}

func (f *fakeVM) dial(_ context.Context) (io.ReadWriteCloser, error) {
	f.dials.Add(1)
	relay, vm := net.Pipe()
	go func() {
		defer close(f.done)
		defer func() { _ = vm.Close() }()
		_, _ = io.WriteString(vm, "RFB 003.008\n")
		v := make([]byte, 12)
		if _, err := io.ReadFull(vm, v); err != nil {
			return
		}
		types := f.types
		if types == nil {
			types = []byte{secNone}
		}
		_, _ = vm.Write(append([]byte{byte(len(types))}, types...)) //nolint:gosec // a test's one or two types
		c := make([]byte, 1)
		if _, err := io.ReadFull(vm, c); err != nil || c[0] != secNone {
			return
		}
		_, _ = vm.Write([]byte{0, 0, 0, 0})
		_, _ = io.WriteString(vm, "INIT")
		_, _ = io.Copy(&f.got, vm)
	}()
	return relay, nil
}

// serve runs a relay on a loopback port for the test, returning its
// address. Once the test ends, nothing of the relay's runs on.
func serve(t *testing.T, r *Relay) string {
	t.Helper()
	leaktest.Check(t)
	var lc net.ListenConfig
	l, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = r.Serve(ctx, l)
	}()
	t.Cleanup(func() { cancel(); <-done })
	return l.Addr().String()
}

// emfileListener fails its first fails Accepts with EMFILE, as a process out
// of files does, its listener still open.
type emfileListener struct {
	net.Listener
	fails atomic.Int32
}

func (l *emfileListener) Accept() (net.Conn, error) {
	if l.fails.Add(-1) >= 0 {
		return nil, &net.OpError{Op: "accept", Net: "tcp", Err: os.NewSyscallError("accept", syscall.EMFILE)}
	}
	return l.Listener.Accept()
}

// A listener that runs out of files is tried again, the run of errors logged
// once, and the relay goes on carrying viewers.
func TestRelayAcceptRetries(t *testing.T) {
	leaktest.Check(t)
	vm := &fakeVM{done: make(chan struct{})}
	r := newRelay(vm, false)
	var logged atomic.Int32
	r.Logf = func(format string, _ ...any) {
		if strings.HasPrefix(format, "accepting a viewer") {
			logged.Add(1)
		}
	}
	var lc net.ListenConfig
	inner, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l := &emfileListener{Listener: inner}
	l.fails.Store(3)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- r.Serve(ctx, l) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Serve: %v", err)
		}
	})
	if _, res, _ := viewer(t, inner.Addr().String(), "RFB 003.008\n", "abcdefgh"); res != resultOK {
		t.Errorf("after the listener ran out of files: result %d", res)
	}
	if n := logged.Load(); n != 1 {
		t.Errorf("logged the run of errors %d times, want once", n)
	}
}

// dial connects to the relay at addr, on this machine's loopback.
func dial(t *testing.T, addr string) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(t.Context(), "tcp", addr)
}

func newRelay(vm *fakeVM, clipboard bool) *Relay {
	return &Relay{
		Password: "abcdefgh", Clipboard: clipboard, Dial: vm.dial, Logf: func(string, ...any) {},
		Timeout: 5 * time.Second, FailDelay: 10 * time.Millisecond,
	}
}

// viewer connects as a VNC viewer with version, answering with password,
// and returns the connection and the server's result.
func viewer(t *testing.T, addr, version, password string) (net.Conn, uint32, string) {
	t.Helper()
	c, err := dial(t, addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	res, reason, err := handshake(c, version, password)
	if err != nil {
		t.Fatal(err)
	}
	return c, res, reason
}

// handshake is a VNC viewer's side of the handshake on c, with version,
// answering with password, up to the server's result, and its reason.
func handshake(c net.Conn, version, password string) (uint32, string, error) {
	v := make([]byte, 12)
	if _, err := io.ReadFull(c, v); err != nil || string(v) != "RFB 003.008\n" {
		return 0, "", fmt.Errorf("version %q, %v", v, err) //nolint:errorlint // err may be nil, the version wrong
	}
	_, _ = io.WriteString(c, version)
	if version == "RFB 003.003\n" {
		var sec uint32
		if err := binary.Read(c, binary.BigEndian, &sec); err != nil || sec != secVncAuth {
			return 0, "", fmt.Errorf("security type %d, %v", sec, err) //nolint:errorlint // err may be nil, the type wrong
		}
	} else {
		types := make([]byte, 2)
		if _, err := io.ReadFull(c, types); err != nil || !bytes.Equal(types, []byte{1, secVncAuth}) {
			return 0, "", fmt.Errorf("security types %v, %v", types, err) //nolint:errorlint // err may be nil, the types wrong
		}
		_, _ = c.Write([]byte{secVncAuth})
	}
	ch := make([]byte, 16)
	if _, err := io.ReadFull(c, ch); err != nil {
		return 0, "", err
	}
	ans, _ := Response(password, ch)
	_, _ = c.Write(ans)
	var res uint32
	if err := binary.Read(c, binary.BigEndian, &res); err != nil {
		return 0, "", err
	}
	reason := ""
	if res != resultOK && version == "RFB 003.008\n" {
		var n uint32
		_ = binary.Read(c, binary.BigEndian, &n)
		b := make([]byte, n)
		_, _ = io.ReadFull(c, b)
		reason = string(b)
	}
	return res, reason, nil
}

func TestRelayWrongPassword(t *testing.T) {
	vm := &fakeVM{done: make(chan struct{})}
	addr := serve(t, newRelay(vm, false))
	for _, v := range []string{"RFB 003.008\n", "RFB 003.003\n", "RFB 003.007\n"} {
		c, res, reason := viewer(t, addr, v, "abcdefgj")
		if res != resultFail {
			t.Errorf("%q: result %d", v, res)
		}
		if v == "RFB 003.008\n" && reason != "authentication failed" {
			t.Errorf("reason %q", reason)
		}
		if _, err := c.Read(make([]byte, 1)); err == nil {
			t.Errorf("%q: the connection stays open", v)
		}
	}
	if n := vm.dials.Load(); n != 0 {
		t.Errorf("the VM dialled %d times for wrong passwords", n)
	}
}

func TestRelayNotAViewer(t *testing.T) {
	vm := &fakeVM{done: make(chan struct{})}
	addr := serve(t, newRelay(vm, false))
	c, err := dial(t, addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = io.ReadFull(c, make([]byte, 12))
	_, _ = io.WriteString(c, "GET / HTTP/1.")
	_, _ = io.ReadAll(c) // ended, or reset
	if vm.dials.Load() != 0 {
		t.Error("the VM dialled")
	}
}

// messages are a viewer's, after ClientInit: a key event, a clipboard,
// an extended clipboard one, a pointer event.
func messages() (all, noClipboard []byte) {
	key := []byte{msgKeyEvent, 1, 0, 0, 0, 0, 0, 0x61}
	clip := append([]byte{msgClientCutText, 0, 0, 0, 0, 0, 0, 6}, "secret"...)
	ext := []byte{msgClientCutText, 0, 0, 0, 0xff, 0xff, 0xff, 0xfc, 1, 2, 3, 4}
	ptr := []byte{msgPointerEvent, 0, 0, 1, 0, 2}
	enc := []byte{msgSetEncodings, 0, 0, 2, 0, 0, 0, 0, 0xff, 0xff, 0xfe, 0xfe}
	fence := []byte{msgFence, 0, 0, 0, 0, 0, 0, 1, 2, 9, 9}
	all = bytes.Join([][]byte{{1}, key, clip, ext, ptr, enc, fence}, nil)
	noClipboard = bytes.Join([][]byte{{1}, key, ptr, enc, fence}, nil)
	return all, noClipboard
}

func TestRelayClipboard(t *testing.T) {
	all, noClip := messages()
	for _, clipboard := range []bool{false, true} {
		vm := &fakeVM{done: make(chan struct{})}
		addr := serve(t, newRelay(vm, clipboard))
		c, res, _ := viewer(t, addr, "RFB 003.008\n", "abcdefgh")
		if res != resultOK {
			t.Fatalf("result %d", res)
		}
		init := make([]byte, 4)
		if _, err := io.ReadFull(c, init); err != nil || string(init) != "INIT" {
			t.Fatalf("ServerInit %q, %v", init, err)
		}
		_, _ = c.Write(all)
		_ = c.Close()
		<-vm.done
		want := noClip
		if clipboard {
			want = all
		}
		if !bytes.Equal(vm.got.Bytes(), want) {
			t.Errorf("clipboard %v: the VM got %v, want %v", clipboard, vm.got.Bytes(), want)
		}
	}
}

func TestRelayUnknownMessage(t *testing.T) {
	vm := &fakeVM{done: make(chan struct{})}
	addr := serve(t, newRelay(vm, false))
	c, _, _ := viewer(t, addr, "RFB 003.008\n", "abcdefgh")
	_, _ = io.ReadFull(c, make([]byte, 4))
	key := []byte{msgKeyEvent, 1, 0, 0, 0, 0, 0, 0x61}
	_, _ = c.Write(bytes.Join([][]byte{{1}, key, {99, 1, 2, 3}, key}, nil))
	<-vm.done
	if want := append([]byte{1}, key...); !bytes.Equal(vm.got.Bytes(), want) {
		t.Errorf("the VM got %v, want %v", vm.got.Bytes(), want)
	}
}

func TestRelayVMAsksForPassword(t *testing.T) {
	vm := &fakeVM{types: []byte{secVncAuth}, done: make(chan struct{})}
	addr := serve(t, newRelay(vm, false))
	_, res, reason := viewer(t, addr, "RFB 003.008\n", "abcdefgh")
	if res != resultFail || !strings.Contains(reason, "isn't answering") {
		t.Errorf("result %d %q", res, reason)
	}
}

// scriptedVM is the VM's side of its server's handshake, as FuzzHandshakeVM plays it: what it
// says, and what the relay wrote to it.
type scriptedVM struct {
	says  *bytes.Reader
	wrote bytes.Buffer
}

func (s *scriptedVM) Read(p []byte) (int, error)  { return s.says.Read(p) }
func (s *scriptedVM) Write(p []byte) (int, error) { return s.wrote.Write(p) }

// FuzzHandshakeVM: whatever the VM's server says, the relay's handshake with it succeeds only for
// version 3.8 or later, a list of security types that has None, and an OK result, reading no more
// than those; it writes only version 3.8, then None, and None only from a list that has it; and
// its error, which goes in the log, stays short.
func FuzzHandshakeVM(f *testing.F) {
	ok := func(version string, types ...byte) []byte {
		b := append([]byte(version), byte(len(types))) //nolint:gosec // G115: a seed's few types
		return binary.BigEndian.AppendUint32(append(b, types...), resultOK)
	}
	f.Add(ok("RFB 003.008\n", secNone))
	f.Add(ok("RFB 003.889\n", secVncAuth, secNone))
	f.Add(ok("RFB 003.007\n", secNone))
	f.Add(ok("RFB 003.008\n", secVncAuth))
	f.Add(ok("RFB 003.008\n"))
	f.Add([]byte("RFB 003.008\n\x01\x01\x00\x00\x00\x01"))
	f.Add([]byte("HTTP/1.1 200"))
	f.Fuzz(func(t *testing.T, says []byte) {
		vm := &scriptedVM{says: bytes.NewReader(says)}
		err := handshakeVM(vm)
		read := len(says) - vm.says.Len()
		const hello = "RFB 003.008\n"
		w := vm.wrote.String()
		if w != "" && w != hello && w != hello+string([]byte{secNone}) {
			t.Fatalf("wrote %q", w)
		}
		if err != nil {
			if len(err.Error()) > 2048 { // at most 255 types, a number each
				t.Fatalf("an error of %d bytes", len(err.Error()))
			}
			if w == hello+string([]byte{secNone}) && !bytes.Contains(says[min(13, len(says)):min(read, len(says))], []byte{secNone}) {
				t.Fatalf("chose None from a list without it: %q", says[:read])
			}
			return
		}
		var major, minor int
		n := int(says[12])
		_, serr := fmt.Sscanf(string(says[:12]), "RFB %03d.%03d\n", &major, &minor)
		switch {
		case serr != nil || major != 3 || minor < 8:
			t.Fatalf("took the version %q", says[:12])
		case read != 12+1+n+4 || n == 0 || !bytes.Contains(says[13:13+n], []byte{secNone}):
			t.Fatalf("took %q, reading %d bytes", says, read)
		case binary.BigEndian.Uint32(says[13+n:]) != resultOK || w != hello+string([]byte{secNone}):
			t.Fatalf("took %q, writing %q", says, w)
		}
	})
}
