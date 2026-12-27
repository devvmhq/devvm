package exectest

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"

	"github.com/devvmhq/devvm/internal/skiptest"
)

// A program is written whole, in place of what was there, with its mode.
func TestWriteFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "program")
	for _, body := range []string{"#!/bin/sh\necho first, the longer\n", "#!/bin/sh\necho then\n"} {
		if err := WriteFile(p, []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
		if b, err := os.ReadFile(p); err != nil || string(b) != body { //nolint:gosec // the test's own file
			t.Errorf("read %q, %v, want %q", b, err, body)
		}
	}
	if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("its mode: %v, %v", fi, err)
	}
	if err := WriteFile(filepath.Join(p, "below"), nil, 0o700); !errors.Is(err, syscall.ENOTDIR) {
		t.Errorf("below a file: %v", err)
	}
}

// While WriteFile has a program open, no process can start: every start
// takes syscall.ForkLock for writing, which WriteFile holds for reading. The
// program is a FIFO, so WriteFile stays in its write until the test reads
// it. It isn't parallel, so no other test here holds the lock.
func TestWriteFileHoldsForkLock(t *testing.T) {
	p := filepath.Join(t.TempDir(), "program")
	if err := syscall.Mkfifo(p, 0o700); err != nil {
		t.Fatal(err)
	}
	// Far more than a FIFO holds.
	program := bytes.Repeat([]byte("#"), 4<<20)
	written := make(chan error, 1)
	go func() { written <- WriteFile(p, program, 0o700) }()
	r, err := os.Open(p) //nolint:gosec // the test's own file, which opens once WriteFile has opened it too
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	if syscall.ForkLock.TryLock() {
		syscall.ForkLock.Unlock()
		t.Error("a process can start while the program is open")
	}
	if n, err := io.Copy(io.Discard, r); err != nil || n != int64(len(program)) {
		t.Errorf("read %d bytes, %v; want %d", n, err, len(program))
	}
	if err := <-written; err != nil {
		t.Error(err)
	}
	if !syscall.ForkLock.TryLock() {
		t.Fatal("the lock is still held once the program is written")
	}
	syscall.ForkLock.Unlock()
}

// A program that a process has open for writing doesn't run on Linux, which
// is why WriteFile holds the lock, and runs once it's closed.
func TestBusyProgramRefused(t *testing.T) {
	if runtime.GOOS != "linux" {
		skiptest.Skip(t, skiptest.NotOS("linux"), "only Linux refuses to run a file that's open for writing")
	}
	p := filepath.Join(t.TempDir(), "program")
	if err := WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_APPEND, 0) //nolint:gosec // the test's own program
	if err != nil {
		t.Fatal(err)
	}
	if err := exec.CommandContext(t.Context(), p).Run(); !errors.Is(err, syscall.ETXTBSY) { //nolint:gosec // the test's own program
		t.Errorf("run while it's open for writing: %v, want %v", err, syscall.ETXTBSY)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := exec.CommandContext(t.Context(), p).Run(); err != nil { //nolint:gosec // the test's own program
		t.Errorf("run once it's closed: %v", err)
	}
}
