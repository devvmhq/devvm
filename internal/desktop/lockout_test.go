package desktop

import (
	"context"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"github.com/devvmhq/devvm/internal/memnet"
)

// answered is what a viewer got and when, on the bubble's clock since the
// relay started: its result, or err when the relay ended its connection
// before one.
type answered struct {
	res uint32
	err error
	at  time.Duration
}

// lockoutRelay serves a relay with timeout and a second's FailDelay on a
// network in memory, in the test's bubble. ask connects a viewer, which
// answers with password and then closes, and returns what it got; stop
// ends the relay, and served is Serve's return.
func lockoutRelay(t *testing.T, timeout time.Duration) (ask func(password string) <-chan answered, stop func(), served <-chan error) {
	t.Helper()
	var n memnet.Network
	l, err := n.Listen("relay")
	if err != nil {
		t.Fatal(err)
	}
	r := &Relay{
		Password: "abcdefgh", Logf: func(string, ...any) {},
		Dial: func(ctx context.Context) (io.ReadWriteCloser, error) {
			return (&fakeVM{done: make(chan struct{})}).dial(ctx)
		},
		Timeout: timeout, FailDelay: time.Second,
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- r.Serve(ctx, l) }()
	start := time.Now()
	ask = func(password string) <-chan answered {
		got := make(chan answered, 1)
		go func() {
			c, err := n.Dial("relay")
			if err != nil {
				got <- answered{err: err}
				return
			}
			defer func() { _ = c.Close() }()
			res, _, err := handshake(c, "RFB 003.008\n", password)
			got <- answered{res: res, err: err, at: time.Since(start)}
		}()
		return got
	}
	return ask, cancel, done
}

// The lockout is as strong as it is: after a wrong password, no check,
// right or wrong, is answered before FailDelay has passed since it, and
// the wrong one is told so then; with no wrong one in the last FailDelay,
// the password passes at once. Checks take their turns in the order
// their viewers sent them, so a viewer waits only for the wrong ones
// sent before its own.
func TestRelayLockout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ask, stop, served := lockoutRelay(t, 15*time.Second)
		w1 := ask("abcdefgj")
		time.Sleep(100 * time.Millisecond)
		v1 := ask("abcdefgh")
		time.Sleep(100 * time.Millisecond)
		w2 := ask("abcdefgj")
		for name, c := range map[string]struct {
			got  <-chan answered
			res  uint32
			when time.Duration
		}{
			"the first wrong one": {w1, resultFail, time.Second},
			"the password after":  {v1, resultOK, time.Second},
			"a wrong one after":   {w2, resultFail, 2 * time.Second},
		} {
			if a := <-c.got; a.err != nil || a.res != c.res || a.at != c.when {
				t.Errorf("%s: %+v, want %d at %v", name, a, c.res, c.when)
			}
		}
		time.Sleep(500 * time.Millisecond)
		if a := <-ask("abcdefgh"); a.err != nil || a.res != resultOK || a.at != 2500*time.Millisecond {
			t.Errorf("the password with no wrong one in the last second: %+v", a)
		}
		w3 := ask("abcdefgj")
		time.Sleep(100 * time.Millisecond)
		if a := <-ask("abcdefgh"); a.err != nil || a.res != resultOK || a.at != 3500*time.Millisecond {
			t.Errorf("the password a tenth of a second after a wrong one: %+v", a)
		}
		if a := <-w3; a.res != resultFail || a.at != 3500*time.Millisecond {
			t.Errorf("the wrong one: %+v", a)
		}
		stop()
		if err := <-served; err != nil {
			t.Errorf("Serve: %v", err)
		}
	})
}

// A wrong password's wait holds no lock: a viewer waiting for its turn
// behind wrong ones stops waiting at its handshake's deadline, and the
// relay ends at once while wrong ones wait.
func TestRelayLockoutWaitsEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ask, stop, served := lockoutRelay(t, 2500*time.Millisecond)
		for range 4 {
			ask("abcdefgj")
		}
		time.Sleep(100 * time.Millisecond)
		if a := <-ask("abcdefgh"); a.err == nil || a.at != 2600*time.Millisecond {
			t.Errorf("a viewer behind four wrong ones: %+v, want its connection ended at its deadline", a)
		}
		for range 3 {
			ask("abcdefgj")
		}
		time.Sleep(100 * time.Millisecond)
		stop()
		synctest.Wait()
		select {
		case err := <-served:
			if err != nil {
				t.Errorf("Serve: %v", err)
			}
		default:
			t.Errorf("the relay didn't end while wrong passwords waited, only later: %v", <-served)
		}
	})
}
