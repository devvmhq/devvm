package vm

import (
	"context"
	"errors"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/vmname"
)

// Stops stops VMs: the folder's (devvm stop), the VMs a command line
// names from any folder (devvm stop VM...), and every VM that runs
// (devvm stop --all).
type Stops struct{ *Env }

// Stop stops the folder's VM, its proxy and its link session. Then, the
// VM being stopped, the .git protection chosen while it ran is set, .git
// is locked again and checked (on Linux, set-id files too) as on a
// launch that finds it stopped (starter.hostChecks), and its ssh config
// entry goes, all under a status line.
func (e Stops) Stop(ctx context.Context) error {
	t, err := e.finder.target(ctx, need{has: hasMade})
	if err != nil {
		return err
	}
	return e.stopTarget(ctx, t, func() error { return e.starter.hostChecks(ctx, t, false, false) })
}

// StopVMs stops the VMs that names give (finder.resolve), from any
// folder, each as Stop stops this folder's (stopNamed). Every name is
// resolved before any VM stops, so one that names no VM, or more than
// one, stops none. With more than one VM, each failure is said as it
// happens (stop_named_failed) and the rest still stop, and the failures
// are counted at the end (stop_some_failed).
func (e Stops) StopVMs(ctx context.Context, names []string) error {
	var vms []vmname.VM
	given := map[vmname.VM]string{}
	for _, name := range names {
		vm, err := e.finder.resolve(name)
		if err != nil {
			return err
		}
		if _, ok := given[vm]; !ok {
			vms = append(vms, vm)
			given[vm] = name
		}
	}
	if len(vms) == 1 {
		return e.stopNamed(ctx, vms[0], given[vms[0]])
	}
	return e.stopEach(ctx, vms, given)
}

// StopAll stops every project VM that runs (devvm stop --all), each as
// StopVMs stops one, but one still being made, which another devvm's
// creation would lose, said and left running (stop_all_unfinished).
func (e Stops) StopAll(ctx context.Context) error {
	inv, err := func() (*Inventory, error) {
		defer e.Status(msg.ReadingVMs())()
		return ReadInventory(ctx, e.Dirs, e.Registry, AllBackends)
	}()
	if err != nil {
		return err
	}
	// A backend that can't list its VMs fails it: devvm stop --all stops
	// none rather than some, saying why.
	if err := inv.Err(); err != nil {
		return err
	}
	var vms []vmname.VM
	given := map[vmname.VM]string{}
	for _, k := range inv.VMs {
		if !k.Listed || !k.Name.IsProject() || k.Instance.Status != backend.StatusRunning || k.State == nil || !k.State.Exists() {
			continue
		}
		if !k.State.Finished() {
			e.Note(msg.StopAllUnfinished(k.Name))
			continue
		}
		vms = append(vms, k.Name)
		given[k.Name] = k.Name.String()
	}
	if len(vms) == 0 {
		e.Info(msg.StopNoneRunning())
		return nil
	}
	return e.stopEach(ctx, vms, given)
}

// stopEach stops vms in turn (stopNamed), each given as given says,
// saying each failure and going on, and returns how many failed
// (stop_some_failed); an interrupt ends it. A failure that's a message,
// as nearly every one is and names its VM, is said as it is, with its
// doc link; any other is said in stop_named_failed, which names the VM.
func (e Stops) stopEach(ctx context.Context, vms []vmname.VM, given map[vmname.VM]string) error {
	failed := 0
	for _, vm := range vms {
		if err := e.stopNamed(ctx, vm, given[vm]); err != nil {
			if ctx.Err() != nil {
				return err
			}
			failed++
			if m, ok := errors.AsType[msg.M](err); ok {
				e.Warn(m)
			} else {
				e.Warn(msg.StopNamedFailed(err.Error(), vm).Because(err))
			}
		}
	}
	if failed > 0 {
		return msg.StopSomeFailed(failed)
	}
	return nil
}

// stopNamed stops vm, which name gave, as Stop stops this folder's VM,
// whatever its folder is: one made for an earlier folder at its path,
// one whose folder is gone or not connected, and one whose folder devvm
// can't read are stopped too. Only one whose creation didn't finish, or
// that its backend lost, is refused. Its folder's .git is checked after
// as Stop checks it, only for a folder that's the VM's own (namedChecks).
func (e Stops) stopNamed(ctx context.Context, vm vmname.VM, name string) error {
	lost := func(string) msg.M { return msg.VMLost(vm) }
	t, err := e.finder.targetGiven(ctx, vm, name, need{has: hasMachine, noVM: lost})
	if err != nil {
		return err
	}
	if err := refuseUnfinished(vm, t.st); err != nil {
		return err
	}
	return e.stopTarget(ctx, t, func() error { return e.namedChecks(ctx, t) })
}

// namedChecks are the checks of a stopped VM's folder after stopNamed, in
// this order, as sameFolder sets t.unread and t.other for a folder it
// can't open, a gone one's too: a folder that's gone or not connected
// isn't checked, which it warns of, as host git may run in it, moved,
// unchecked until the VM next starts (stop_git_unchecked); one devvm
// can't read fails once the VM is stopped (stop_folder_unreadable), so a
// VM can't take its folder's read permission away to go unchecked; one
// made for an earlier folder at its path isn't the VM's, so it's left
// alone, which it warns of too, as the VM's own folder, wherever it went,
// goes unchecked (stop_git_other); and the VM's own folder is checked as
// Stop checks it (starter.hostChecks). A --clone VM mounts no folder:
// nothing to check.
func (e Stops) namedChecks(ctx context.Context, t *target) error {
	vm, dir := t.f.Name, t.st.Dir
	switch {
	case isClone(t.st):
		return nil
	case e.FolderOf(ctx, t.st) != FolderThere:
		e.Warn(msg.StopGitUnchecked(dir, vm))
		return nil
	case t.unread != nil:
		return msg.StopFolderUnreadable(dir, vm, unreadableWhy(dir, t.unread)).Because(t.unread)
	case t.other:
		e.Warn(msg.StopGitOther(dir, vm))
		return nil
	}
	return e.starter.hostChecks(ctx, t, false, false)
}

// stopTarget stops t and what runs with it, its proxy, port forwarders
// and link sessions, then runs checks, its folder's (Stop's, or a named
// VM's, namedChecks), and takes it out of devvm's ssh config, under a
// status line. The VM is stopped whatever the checks say, so it leaves
// the ssh config even when they fail, with their failure.
func (e Stops) stopTarget(ctx context.Context, t *target, checks func() error) error {
	vm := t.f.Name
	defer e.Status(msg.CheckingVM(vm))()
	if t.in.Status == backend.StatusStopped {
		e.Info(msg.AlreadyStopped(vm))
	} else {
		// Pins it ran without, before they're gone with it.
		e.starter.checkRunningPins(ctx, t)
		if err := t.stop(ctx); err != nil {
			return err
		}
		e.Info(msg.Stopped(vm))
	}
	e.Proxy.Stop(vm)
	e.Forwarders.Stop(vm)
	e.linkRuns.stop(ctx, vm)
	if err := checks(); err != nil {
		return errors.Join(err, e.writeSSHConfig(ctx))
	}
	return e.writeSSHConfig(ctx)
}
