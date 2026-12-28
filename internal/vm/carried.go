package vm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strconv"
	"strings"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/state"
)

// carriedDir is the folder in a VM that holds the files an update
// couldn't put back where they were. It's the user's, so every remake
// copies it whole to the new disk, whichever home folder that gets.
const carriedDir = "/var/lib/devvm/carried"

// carriedInVM is a VM's carried section: whether carriedDir may hold
// files. What puts files there records it first, and a remake that copied
// some records it again. It's what a remake with a clean home, which
// needs the old VM for nothing else, starts it for.
type carriedInVM struct {
	Has bool `json:"has,omitempty"`
}

// setCarried records in st, inside st.Update, that its VM's carriedDir
// may hold files.
func setCarried(st *state.VM) error {
	return edit(st, carriedSection, func(c *carriedInVM) error { c.Has = true; return nil })
}

// carried copies a VM's carriedDir through a remake, with carried.sh
// (assets/guest/carried.sh) in both VMs, as root: a tar stream that
// devvm keeps in the VM's folder (paths.Saved.Carried) and never unpacks.
type carried struct{ *Env }

// save saves the running VM's carriedDir, and returns the bytes it took,
// 0 when there's nothing in it, which saves nothing. The VM counts them
// first, so devvm checks that this machine has the room before it writes
// any, and takes that many exactly: a VM can't make devvm write more than
// it checked, and a stream cut short isn't taken for a whole one. command
// is the remake's, as typed.
func (e carried) save(ctx context.Context, t *target, command string) (int64, error) {
	vm := t.f.Name
	defer e.Status(msg.SavingCarried(carriedDir, vm))()
	n, err := e.measure(ctx, t)
	if err != nil {
		return 0, e.failed(ctx, err, msg.RemakeCarriedFailed(command, carriedDir, vm))
	}
	if n == 0 {
		return 0, nil
	}
	file := e.Dirs.VM(vm)
	if err := (backend.Space{Free: e.FreeSpace}).CheckDir(file.Dir, vm.String(), t.b.Floors().VM+uint64(n)); err != nil { //nolint:gosec // G115: measure returns no negative number
		return 0, err
	}
	e.Info(msg.SavingCarried(carriedDir, vm))
	err = saves(e).write(file.Saved().Carried(), func(w io.Writer) error {
		run, cancel := context.WithCancel(ctx)
		defer cancel()
		out := &bounded{to: w, max: int(n), cancel: cancel}
		err := e.run(run, t, "save", backend.ExecOpts{Stdout: out, Stderr: e.vmLog()})
		if ctx.Err() == nil && (out.over || err == nil && int64(out.n) != n) {
			return msg.RemakeCarriedChanged(command, carriedDir, strconv.FormatInt(n, 10), vm)
		}
		if err != nil {
			return e.failed(ctx, err, msg.RemakeCarriedFailed(command, carriedDir, vm))
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}

// carriedCountMax bounds what the VM prints for a count.
const carriedCountMax = 32

// measure is how many bytes the VM says save's stream has.
func (e carried) measure(ctx context.Context, t *target) (int64, error) {
	run, cancel := context.WithCancel(ctx)
	defer cancel()
	out := &bounded{max: carriedCountMax, cancel: cancel}
	if err := e.run(run, t, "measure", backend.ExecOpts{Stdout: out, Stderr: e.vmLog()}); err != nil {
		return 0, err
	}
	if out.over {
		return 0, errBounded
	}
	n, err := strconv.ParseInt(strings.TrimSpace(out.String()), 10, 64)
	if err != nil {
		return 0, err
	}
	if n < 0 {
		return 0, fmt.Errorf("it counted %d bytes", n)
	}
	return n, nil
}

// restore puts what save saved, n bytes, into the new VM's carriedDir. A
// file that's gone or of another length fails, so the old machine is never
// deleted for a new one without them.
func (e carried) restore(ctx context.Context, t *target, n int64) error {
	vm := t.f.Name
	e.Info(msg.RestoringCarried(carriedDir, vm))
	defer e.Status(msg.RestoringCarried(carriedDir, vm))()
	failed := msg.RemakeCarriedRestoreFailed(carriedDir, vm)
	f, err := os.Open(e.Dirs.VM(vm).Saved().Carried()) //nolint:forbidigo // a file devvm wrote itself from the VM's stream, in its data folder
	if err != nil {
		return e.failed(ctx, err, failed)
	}
	defer func() { _ = f.Close() }()
	if fi, err := f.Stat(); err != nil {
		return e.failed(ctx, err, failed)
	} else if fi.Size() != n {
		return e.failed(ctx, fmt.Errorf("the saved file has %d bytes, not %d", fi.Size(), n), failed)
	}
	log := e.vmLog()
	if err := e.run(ctx, t, "restore", backend.ExecOpts{Stdin: f, Stdout: log, Stderr: log}); err != nil {
		return e.failed(ctx, err, failed)
	}
	return nil
}

// run runs carried.sh's cmd on carriedDir in t's running VM, the script
// itself an argument of bash -c, so nothing of it is left on disk. The
// connection carries no SSH agent: it's the backend's Exec as it is.
func (e carried) run(ctx context.Context, t *target, cmd string, o backend.ExecOpts) error {
	script, err := fs.ReadFile(e.Assets, "guest/carried.sh")
	if err != nil {
		return err
	}
	return t.b.Exec(ctx, t.f.Name, carriedArgv(string(script), cmd, carriedDir), o)
}

// carriedArgv is the command that runs carried.sh, the script, with cmd
// on dir.
func carriedArgv(script, cmd, dir string) []string {
	return []string{"bash", "-c", script, "devvm-carried", cmd, dir}
}

// failed is m, with err in the run log, or ctx's error for an interrupt.
func (e carried) failed(ctx context.Context, err error, m msg.M) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	_, _ = io.WriteString(e.LogWriter(), "devvm: copying "+carriedDir+": "+err.Error()+"\n")
	return backend.Logged(m)
}

// lost reports whether the VM's saved carriedDir is gone, for a remake
// whose old machine is gone too.
func (e carried) lost(t *target) bool {
	_, err := os.Stat(e.Dirs.VM(t.f.Name).Saved().Carried())
	return errors.Is(err, fs.ErrNotExist)
}
