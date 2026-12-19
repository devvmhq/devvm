package exectest

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"syscall"
	"testing"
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

// With other goroutines starting processes all the while, each program
// WriteFile writes runs at once. The control is os.WriteFile, whose
// programs are busy in the same storm: a host where none is proves nothing.
func TestWriteFileRunsAtOnce(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("only Linux refuses to run a file that's open for writing")
	}
	dir := t.TempDir()
	stop := make(chan struct{})
	var forks sync.WaitGroup
	defer forks.Wait()
	defer close(stop)
	for range 4 {
		forks.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					_ = exec.CommandContext(t.Context(), "true").Run()
				}
			}
		})
	}
	// Its size keeps the file open for long enough that a process starts
	// meanwhile.
	program := append([]byte("#!/bin/sh\nexit 0\n"), bytes.Repeat([]byte("#"), 4<<20)...)
	// busy is how many of n programs that write writes are busy when
	// they're run, and how many it tried, stopping at the first when once.
	busy := func(name string, write func(string, []byte, fs.FileMode) error, n int, once bool) (found, tries int) {
		for i := range n {
			tries++
			p := filepath.Join(dir, name+strconv.Itoa(i))
			if err := write(p, program, 0o700); err != nil {
				t.Fatal(err)
			}
			err := exec.CommandContext(t.Context(), p).Run() //nolint:gosec // the test's own program
			if err != nil && !errors.Is(err, syscall.ETXTBSY) {
				t.Fatalf("%s %d: %v", name, i, err)
			}
			if err != nil {
				found++
			}
			if err := os.Remove(p); err != nil {
				t.Fatal(err)
			}
			if once && found > 0 {
				break
			}
		}
		return found, tries
	}
	found, tries := busy("bare", os.WriteFile, 1000, true)
	if found == 0 {
		t.Skipf("no process started while os.WriteFile had a program open, in %d tries", tries)
	}
	// Ten times what the control took, so a WriteFile that let processes
	// start would have busy ones too.
	if found, tries := busy("program", WriteFile, max(100, 10*tries), false); found > 0 {
		t.Errorf("%d of %d programs were busy", found, tries)
	}
}
