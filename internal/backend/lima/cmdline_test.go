package lima

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/safefile"
)

// placeCmdline writes the command line where there's none yet, and a FIFO
// a hostagent the VM took over left in kernel.cmdline's place fails the
// start at once, never waited on.
func TestPlaceCmdlineFIFO(t *testing.T) {
	d := paths.Dirs{Lima: t.TempDir()}
	in := instance{Name: "v", Config: &config{Images: []limaImage{{Kernel: &limaKernel{Cmdline: "root=/dev/vda rw"}}}}}
	path := filepath.Join(d.LimaVM(in.Name), "kernel.cmdline")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := placeCmdline(d, in); err != nil {
		t.Fatalf("none yet: %v", err)
	}
	if b, err := os.ReadFile(path); err != nil || len(b) == 0 { //nolint:gosec // the test's own file
		t.Fatalf("wrote %q, %v", b, err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := placeCmdline(d, in); !errors.Is(err, safefile.ErrNotRegular) {
		t.Errorf("a FIFO: %v", err)
	}
}
