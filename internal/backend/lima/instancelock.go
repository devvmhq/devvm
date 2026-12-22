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
// remake's among them. limactl start never gets it, as the hostagent it
// leaves running would keep it.
type instanceLock struct {
	*Lima
	vm vmname.VM
}

// hold takes the lock, waiting for a command that has it, for this devvm
// and for cmds, which it starts next. release lets go of it once cmds have
// ended, and deletes its file unless another has the lock by then, or one
// of cmds left something running.
func (k instanceLock) hold(ctx context.Context, cmds ...*exec.Cmd) (release func(), err error) {
	if err := state.PrivateDir(k.Dirs.Run()); err != nil {
		return nil, err
	}
	path := paths.InstanceLock(k.Dirs, k.vm)
	unlock, err := platform.LockFileWith(ctx, path, msg.Waiting(k.Status, msg.InstanceWaiting(shown(ctx, k.vm))), cmds...)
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
func (k instanceLock) delete(ctx context.Context) error {
	cmd := k.limactl(ctx, "delete", "-f", k.vm.String())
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
	if err := k.Runner.Run(ctx, msg.Deleting(shown(ctx, k.vm)), cmd); err != nil {
		return backend.Logged(msg.DeleteFailed(k.vm))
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
