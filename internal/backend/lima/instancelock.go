package lima

import (
	"context"
	"os"
	"os/exec"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/platform"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/vmname"
)

// instanceLock is the lock on vm's instance (paths.InstanceLock),
// which each command that makes, changes or deletes the instance's folder
// holds as it runs. A devvm that's killed leaves its limactl running, and
// a limactl writes to the folder by its path: without the lock, the next
// devvm could put another disk at that path, and lose it to the limactl
// before.
//
// It's the last lock taken: a devvm that has it takes no other but another
// instance's (Rename), so it can be waited for under any, an image's or a
// remake's among them, and the VM's pid lock (vmPIDs.lock) among them,
// which delete takes first. limactl start never gets it, as the
// hostagent it leaves running would keep it.
type instanceLock struct {
	*Lima
	vm vmname.VM
}

// hold takes the lock, waiting for a command that has it, for this devvm
// and for cmds, which it starts next (holdVM).
func (k instanceLock) hold(ctx context.Context, cmds ...*exec.Cmd) (release func(), err error) {
	return holdVM(ctx, k.Lima, paths.InstanceLock(k.Dirs, k.vm), k.vm, cmds...)
}

// holdVM takes the lock at path, one of the VM vm's in the run folder,
// waiting for a command that has it (instance_waiting), for this devvm and
// for cmds, which it starts next. release lets go of it once cmds have
// ended, and deletes its file unless another has the lock by then, or one
// of cmds left something running.
func holdVM(ctx context.Context, l *Lima, path string, vm vmname.VM, cmds ...*exec.Cmd) (release func(), err error) {
	if err := state.PrivateDir(l.Dirs.Run()); err != nil {
		return nil, err
	}
	unlock, err := platform.LockFileWith(ctx, path, msg.Waiting(l.Status, msg.InstanceWaiting(shown(ctx, vm))), cmds...)
	if err != nil {
		return nil, err
	}
	return func() {
		unlock()
		if last, ok, err := platform.TryLockFile(path); err == nil && ok {
			_ = os.Remove(path)
			last()
		}
	}, nil
}

// settle waits for a command that has the lock, such as a killed devvm's.
func (k instanceLock) settle(ctx context.Context) error {
	release, err := k.hold(ctx)
	if err != nil {
		return err
	}
	release()
	return nil
}

// delete deletes the instance under the lock. limactl delete refuses one
// without its lima.yaml, as a clone may still be writing it: under the
// lock none is, so it's what a clone or a delete that was cut short left,
// and its folder is deleted instead.
//
// limactl delete -f stops the VM by its pid files first, so they're
// pinned under the VM's pid lock, taken before this one (vmPIDs.run), and
// it removes the folder last, which fails on the files devvm locked: once
// they're off, the empty folder is devvm's to remove.
func (k instanceLock) delete(ctx context.Context) error {
	cmd := k.limactl(ctx, "delete", "-f", k.vm.String())
	pids, err := vmPIDs(k).lock(ctx, cmd)
	if err != nil {
		return err
	}
	defer pids()
	release, err := k.hold(ctx, cmd)
	if err != nil {
		return err
	}
	defer release()
	if dir := instanceDir(k.Dirs.LimaVM(k.vm)); dir.there() && !dir.hasConfig() {
		if err := os.RemoveAll(string(dir)); err != nil {
			return msg.DeleteFailed(k.vm).Because(err)
		}
		return nil
	}
	run, pin := vmPIDs(k).run(ctx, msg.Deleting(shown(ctx, k.vm)), cmd)
	if pin != nil {
		return msg.DeleteFailed(k.vm).Because(pin)
	}
	if run != nil {
		dir := k.Dirs.LimaVM(k.vm)
		if files, err := os.ReadDir(dir); k.OS != "darwin" || err != nil || len(files) > 0 {
			return backend.Logged(msg.DeleteFailed(k.vm))
		}
		if err := os.Remove(dir); err != nil {
			return msg.DeleteFailed(k.vm).Because(err)
		}
	}
	return nil
}

// run runs cmd, which makes or changes the instance, as step, under the
// lock. failed is what it is when cmd fails.
func (k instanceLock) run(ctx context.Context, step msg.M, cmd *exec.Cmd, failed msg.M) error {
	release, err := k.hold(ctx, cmd)
	if err != nil {
		return err
	}
	defer release()
	if err := k.Runner.Run(ctx, step, cmd); err != nil {
		return backend.Logged(failed)
	}
	return nil
}
