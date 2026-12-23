package tools

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/vmlog"
)

// The daily check ends at its time limit, whatever it's waiting for, and
// its log, which it writes as it runs, is held to its cap meanwhile, as
// its keeper looks every vmlog.KeepEvery.
func TestCheckBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		log := filepath.Join(t.TempDir(), "tools-check.log")
		f, err := os.OpenFile(log, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600) //nolint:gosec // the test's own log
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = f.Close() }()
		line := strings.Repeat("x", 1023) + "\n"
		start := time.Now()
		err = bounded(t.Context(), log, time.Hour, func(ctx context.Context) error {
			for range 3 << 10 {
				if _, err := f.WriteString(line); err != nil {
					return err
				}
			}
			time.Sleep(2 * vmlog.KeepEvery)
			for _, p := range []string{log, log + ".1"} {
				b, err := os.ReadFile(p) //nolint:gosec // the test's own log
				if n := bytes.Count(b, []byte("x")); err != nil || n > vmlog.OwnMax {
					t.Errorf("%s while the check runs: %d bytes of its output, %v; want at most %d", filepath.Base(p), n, err, vmlog.OwnMax)
				}
			}
			<-ctx.Done()
			return ctx.Err()
		})
		if took := time.Since(start); took != time.Hour || !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("the check ended after %v: %v; want at its limit, an hour", took, err)
		}
		if got := msg.NamesOf(err); got != "tools_check_timed_out minutes=60" {
			t.Errorf("the check's failure: %s, want tools_check_timed_out minutes=60", got)
		}
	})
}

// A check that fails before its limit fails as it did, not as one that
// ran out of time.
func TestCheckBoundedFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		failed := errors.New("mise failed")
		err := bounded(t.Context(), filepath.Join(t.TempDir(), "tools-check.log"), time.Hour, func(context.Context) error { return failed })
		if !errors.Is(err, failed) || msg.IDOf(err) != "" {
			t.Errorf("bounded = %v (%s), want the run's own error", err, msg.IDOf(err))
		}
	})
}
