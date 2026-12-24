package vm

import (
	"context"
	"errors"
	"io"
	"os/exec"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/project"
	"github.com/devvmhq/devvm/internal/shell"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/vmssh"
)

// newTarget is the VM named f.Name, for folder f, whose state is st, on b,
// not yet read from its backend (refresh): the finder's, and a new VM's.
func (e *Env) newTarget(f project.Folder, st *state.VM, b backend.Backend) *target {
	return &target{e: e, f: f, st: st, b: b}
}

// refresh reads the VM from its backend again: what it is (t.in) and
// whether it has it (t.exists). The finder reads it first; a start and a
// stop of it then set what they made it (started, stop), as its backend
// would answer, without asking again.
func (t *target) refresh(ctx context.Context) error {
	in, err := t.b.Inspect(ctx, t.f.Name)
	switch {
	case err == nil:
		t.in, t.exists = in, true
	case errors.Is(err, backend.ErrNotFound):
		t.in, t.exists = backend.Instance{}, false
	default:
		return err
	}
	return nil
}

// running is the VM's current start, as its backend tells it apart
// (backend.Run).
func (t *target) running(ctx context.Context) (backend.Run, error) {
	return t.b.Running(ctx, t.f.Name)
}

// stop stops the VM, under a status line, as every stop of a folder's VM
// does (a restart, devvm stop, a move and a remake): it's stopped from
// then on (t.in).
func (t *target) stop(ctx context.Context) error {
	defer t.e.Status(msg.Stopping(t.f.Name))()
	if err := t.b.Stop(ctx, t.f.Name); err != nil {
		return err
	}
	t.in.Status = backend.StatusStopped
	return nil
}

// stopToStart stops the VM to start it again (a restart), once what
// refuses any VM's proxy start, known before (netpolicy.Proxy.Refusal),
// doesn't: a refused restart leaves the VM running as it was, and says
// so when it runs (net_proxy_kept), as a refused launch does. A size its
// state can't hold (storedSize), which the start would refuse, leaves it
// running too.
func (t *target) stopToStart(ctx context.Context) error {
	if _, err := storedSize(t.st); err != nil {
		return err
	}
	if err := t.e.Proxy.Refusal(ctx); err != nil {
		if t.in.Status == backend.StatusRunning {
			t.e.Warn(msg.NetProxyKept(t.f.Name))
		}
		return err
	}
	return t.stop(ctx)
}

// started sets what a start of the VM that asked for w made it (t.in):
// running, with what w asks where it differs, as a backend's Start
// applies it (backend.Apply).
func (t *target) started(w backend.Want) {
	backend.Apply(&t.in, w)
	t.in.Status, t.exists = backend.StatusRunning, true
}

// ensureRunning makes sure the VM runs, for a command that runs in it
// without a shell (an import of agents' history, a remake's home folder;
// one that only saves what the VM holds is ensureRunningToSave's): it
// goes through what every start does (starter.bringUp), .git
// checked, the network tier's self-check and the refusals included.
func (t *target) ensureRunning(ctx context.Context) error {
	_, err := t.e.starter.bringUp(ctx, t, upOpts{})
	return err
}

// ensureRunningToSave is ensureRunning for a command that only saves what
// the VM holds or checks its work before it's deleted (upOpts.save): its
// agents' history exported, its settings saved, devvm rm's check. done,
// which the caller runs once that's over, stops the VM again (stopSaved),
// unless the command holds it up itself (saveHeld); a start that fails,
// which may have booted it, stops it at once. Only a VM that a start to
// save tried to boot is stopped (savedBoot, which bringUp sets when it
// finds the VM stopped), never one that ran when its start read it.
func (t *target) ensureRunningToSave(ctx context.Context) (done func(), err error) {
	done = func() {
		if !t.saveHeld {
			t.stopSaved(ctx)
		}
	}
	if _, err := t.e.starter.bringUp(ctx, t, upOpts{save: true}); err != nil {
		done()
		return nil, err
	}
	return done, nil
}

// stopSaved stops the VM again when a start to save booted it (savedBoot)
// and it runs only so devvm could save its work, its folder being or
// holding a temporary folder (tempOf), which no VM may keep mounted. It
// asks the backend first, as a start that failed partway may have booted
// it, and a VM that's gone, such as one devvm rm deleted, needs nothing.
// A stop that fails, or a check that does, is warned of
// (temp_folder_vm_up), as the VM may then run with the folder mounted. It
// runs on a fresh context, so an interrupt still stops the VM.
func (t *target) stopSaved(ctx context.Context) {
	booted := t.savedBoot
	t.savedBoot = false
	if !booted || tempOf(unsafeOf(t.e.Dirs), t.f.Dir, t.st) == "" {
		return
	}
	ctx = context.WithoutCancel(ctx)
	err := t.refresh(ctx)
	if err == nil && (!t.exists || t.in.Status != backend.StatusRunning) {
		return
	}
	if err == nil {
		err = t.stop(ctx)
	}
	if err != nil {
		t.e.Warn(msg.TempFolderVMUp(t.f.Dir, t.f.Name).Because(err))
	}
}

// exec runs argv in the running VM, its connection carrying the VM's
// agent.
func (t *target) exec(ctx context.Context, argv []string, o backend.ExecOpts) error {
	o.Agent = t.agent
	return t.b.Exec(ctx, t.f.Name, argv, o)
}

// shell is the command that opens a shell in the running VM, in the
// folder it opens in (shellDir): the VM's login shell, over a session of
// devvm's own ssh (session).
func (t *target) shell(ctx context.Context) (backend.Command, error) {
	return t.session(ctx, t.shellDir(ctx, t.e.vmLog()), `exec "$SHELL" --login`)
}

// attach runs argv in the running VM, in /, over a session of devvm's own
// ssh (session) with o's streams, which may be this terminal, as an
// agent's login is (Env.Attach).
func (t *target) attach(ctx context.Context, argv []string, o backend.ExecOpts) error {
	s, err := t.session(ctx, "/", "exec "+shell.QuoteJoin(argv))
	if err != nil {
		return err
	}
	return t.e.Attach(ctx, s, o)
}

// session is the host command that runs command in the running VM, in
// dir, on this terminal when devvm's input is one: devvm's own ssh to it
// (vmssh.Checked, its host keys pinned for its current start), a
// connection of its own carrying the VM's agent, with the host terminal's
// COLORTERM (colorTerm), and the environment devvm started with. Never
// the backend's shell, whose connection a process of the VM's sandbox may
// hold, which would get the terminal.
func (t *target) session(ctx context.Context, dir, command string) (backend.Command, error) {
	stop := t.e.Status(msg.CheckingVM(t.f.Name))
	reach, err := vmssh.Checked(ctx, t.e.Dirs, t.e.Registry.Review, t.b, t.f.Name, vmssh.PinKeys)
	stop()
	if errors.Is(err, vmssh.ErrNoHostKeys) {
		return backend.Command{}, msg.ShellNoHostKeys(t.f.Name).Because(err)
	} else if err != nil {
		return backend.Command{}, err
	}
	path, err := exec.LookPath("ssh")
	if err != nil {
		return backend.Command{}, msg.ProgramMissing("OpenSSH", "ssh")
	}
	if v := colorTerm(t.e.Getenv); v != "" {
		command = "export COLORTERM=" + shell.Quote(v) + " && " + command
	}
	command = "cd " + shell.Quote(dir) + " && " + command
	return backend.Command{Path: path, Args: append([]string{"ssh"}, reach.SSH.SessionArgs(command, t.agent, reach.Options)...), Env: t.e.Environ}, nil
}

// colorTerm is the host terminal's COLORTERM, as getenv has it, that a
// shell or an agent's login in the VM gets: only truecolor and 24bit, the
// values that say the terminal shows 24-bit color, pass; any other, or
// none, is "". Quoting would make any value safe, but devvm sends a VM
// only values it knows.
func colorTerm(getenv func(string) string) string {
	switch v := getenv("COLORTERM"); v {
	case "truecolor", "24bit":
		return v
	}
	return ""
}

// shellDir is the folder in a running VM that its shell and editors open
// in: its project folder, else, for a parent folder's VM, the folder devvm
// runs in (t.sub), at the same path in the VM. A --clone VM's clone is at
// the parent's path: it's the subfolder when the clone has it, else the
// clone's top. The check's errors go to log.
func (t *target) shellDir(ctx context.Context, log io.Writer) string {
	if t.sub == "" {
		return t.f.Dir
	}
	if isClone(t.st) {
		err := t.exec(ctx, []string{"test", "-d", t.sub}, backend.ExecOpts{Stderr: log})
		if err != nil {
			return t.f.Dir
		}
	}
	return t.sub
}

// ownSSH is how devvm's own ssh reaches the running VM (Env.ownSSH).
func (t *target) ownSSH(ctx context.Context) (vmssh.SSH, error) {
	return t.e.ownSSH(ctx, t.b, t.f.Name)
}

// sshHost is the name ssh reaches the VM by: its entry's in devvm's ssh
// config.
func (t *target) sshHost() string {
	return t.e.sshConfig().Host(t.f.Name)
}

// widen is asked before a command that gives the VM more access (cmd, as
// devvm network open) changes it: true for the folder's own VM. A parent
// folder's VM, found from a subfolder, changes only after asking, [y/N],
// which no flag answers.
func (t *target) widen(cmd string) (bool, error) {
	if t.sub == "" {
		return true, nil
	}
	dir, vm := t.f.Dir, t.f.Name
	return t.e.Ask(msg.WidenParentVM(cmd, dir, vm).RefusedWith(msg.WidenParentVMRefused(cmd, dir, vm)))
}
