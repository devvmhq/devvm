package hostgit

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/exectest"
)

// withLimits returns ctx whose host git commands have the limits l, a
// test's shorter ones.
func withLimits(ctx context.Context, l Limits) context.Context {
	return context.WithValue(ctx, limitsKey{}, l)
}

// A read that waits, as git does on a FIFO a repo's config includes, is
// killed at its read limit.
func TestReadLimit(t *testing.T) {
	dir := repo(t)
	fifo := filepath.Join(dir, ".git", "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(dir, ".git", "config")
	b, err := os.ReadFile(cfg) //nolint:gosec // the test's own
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg, append(b, []byte("[include]\n\tpath = "+fifo+"\n")...), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := withLimits(t.Context(), Limits{Read: 300 * time.Millisecond, Stall: time.Hour})
	start := time.Now()
	_, err = Output(ctx, "-C", dir, "config", "--list")
	if err == nil {
		t.Fatal("read a FIFO's config")
	}
	if took := time.Since(start); took > 30*time.Second {
		t.Errorf("killed after %s", took)
	}
}

// A transfer goes on for as long as it makes progress through the
// streams its caller wraps, past its stall limit all told, and is killed
// once it makes none for that long.
func TestStallLimit(t *testing.T) {
	bin := t.TempDir()
	// A git that writes a line every 200ms for 6s, three times its stall
	// limit, then waits.
	stub := "#!/bin/sh\ni=0\nwhile [ $i -lt 30 ]; do echo $i; sleep 0.2; i=$((i+1)); done\nexec sleep 600\n"
	if err := exectest.WriteFile(filepath.Join(bin, "git"), []byte(stub), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	ctx := withLimits(t.Context(), Limits{Read: time.Hour, Stall: 2 * time.Second})
	cmd, p := Transfer(ctx, "fetch")
	var out strings.Builder
	cmd.Stdout = p.Writer(&out)
	start := time.Now()
	err := cmd.Run()
	took := time.Since(start)
	if err == nil {
		t.Fatal("a stalled transfer ran to its end")
	}
	if n := strings.Count(out.String(), "\n"); n != 30 {
		t.Errorf("killed after %d lines, %s: want all 30, as each was progress", n, took)
	}
	if took > time.Minute {
		t.Errorf("killed after %s", took)
	}
}

// Quiet passes git's errors and warnings on and leaves its progress lines
// out, each update ending in a carriage return and the last in ", done.",
// a line past 4096 bytes passed on as it comes; a failed write fails it.
// Reader passes what it reads on.
func TestProgressStreams(t *testing.T) {
	_, p := Transfer(t.Context(), "--version")
	var out strings.Builder
	w := p.Quiet(&out)
	long := strings.Repeat("x", 5000)
	for _, s := range []string{
		"Counting objects:  50% (1/2)\r", "Counting objects: 100% (2/2), done.\n",
		"remote: Compressing objects: 100% (1/1)\rremote: Compressing objects: 100% (1/1), done.\n",
		"warning: one\nfatal: two\n", long + "\n",
	} {
		if n, err := w.Write([]byte(s)); err != nil || n != len(s) {
			t.Fatalf("write %q: %d, %v", s, n, err)
		}
	}
	if got, want := out.String(), "warning: one\nfatal: two\n"+long+"\n"; got != want {
		t.Errorf("passed on %q, want %q", got, want)
	}
	if _, err := p.Quiet(failing{}).Write([]byte("fatal: x\n")); err == nil {
		t.Error("a failed write passed")
	}
	if _, err := p.Quiet(failing{}).Write([]byte(long)); err == nil {
		t.Error("a failed write of a long line passed")
	}
	b, err := io.ReadAll(p.Reader(strings.NewReader("pack")))
	if err != nil || string(b) != "pack" {
		t.Errorf("read %q, %v", b, err)
	}
}

// failing is a writer that fails.
type failing struct{}

func (failing) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

// A transfer whose caller wraps no stream has its stall limit for its
// whole run, so it can't wait for ever either.
func TestStallLimitUnwrapped(t *testing.T) {
	bin := t.TempDir()
	if err := exectest.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\nexec sleep 600\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	ctx := withLimits(t.Context(), Limits{Read: time.Hour, Stall: 200 * time.Millisecond})
	cmd, _ := Transfer(ctx, "fetch")
	cmd.Stdout = io.Discard
	if err := cmd.Run(); err == nil {
		t.Fatal("ran to its end")
	}
}
