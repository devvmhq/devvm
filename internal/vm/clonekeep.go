package vm

import (
	"context"
	"strings"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
)

// A --clone VM's clone is at the folder's path in the VM, which is the
// folder's physical path on the host. On a Linux host that path can be in
// a folder whose files don't last in the VM: Ubuntu's /tmp is a tmpfs,
// emptied at each boot, and systemd-tmpfiles deletes what's gone unused
// in /tmp for 10 days and in /var/tmp for 30; /run and /dev are tmpfs on
// every base. A clone there would go with its work, so the VM keeps it on
// its disk instead (cloneStore), mounted at the folder's path at every
// start (keepClone), where the user and the remote still find it. A macOS
// folder's physical path is never in one: /tmp is /private/tmp there.

// cloneStore is where a VM keeps its clone on its disk when the folder's
// path is in a folder it empties (emptiedDir).
const cloneStore = "/var/lib/devvm/clone"

// keptMark is what keepScript prints when the folder's path holds files
// already, which it leaves as they are: a clone an earlier devvm made at
// the path itself.
const keptMark = "devvm-clone-kept"

// hiddenMark is what keepScript prints when the path holds files and the
// store holds the clone too: files written at the path while the clone
// wasn't mounted, such as after a restart from inside the VM.
const hiddenMark = "devvm-clone-hidden"

// keepScript mounts the VM's clone store at the folder's path ($1), once
// a start: nothing when it's mounted there already, the same folder by
// its device and inode. When the path holds files, which the mount would
// hide, it prints keptMark, or hiddenMark when the store holds files too;
// otherwise it makes both folders, gives the store to the user, and binds
// it there. Its checks run as root, as the mount does, so a folder the
// user can't search hides nothing from them, and a path or a store it
// can't list prints hiddenMark, so the mount never hides what it couldn't
// see and devvm never calls it an older devvm's clone. sudo never asks
// for a password (-n): a VM without passwordless sudo fails the mount.
// The checks follow a link at the path, as the mount does. Files written
// between the check and the mount are hidden, not lost. stat -L -c and
// mount -o bind are BusyBox's too.
const keepScript = `ws=$1 s=` + cloneStore + `
at() { sudo -n stat -L -c %d:%i -- "$1" 2>/dev/null; }
full() { sudo -n test -e "$1" || return 1; o=$(sudo -n ls -A -- "$1" 2>/dev/null) || return 2; [ -n "$o" ]; }
if [ -n "$(at "$s")" ] && [ "$(at "$ws")" = "$(at "$s")" ]; then exit 0; fi
full "$ws"; f=$?
if [ "$f" != 1 ]; then
  full "$s"; g=$?
  if [ "$f" = 2 ] || [ "$g" != 1 ]; then echo ` + hiddenMark + `; else echo ` + keptMark + `; fi
  exit 0
fi
sudo -n mkdir -p -- "$s" "$ws" && sudo -n chown -- "$(id -u):$(id -g)" "$s" && sudo -n mount -o bind -- "$s" "$ws"`

// keepOutMax is the most of keepScript's answer read: one word.
const keepOutMax = 256

// emptiedDir is the folder of the VM that dir, a folder's path in the VM,
// is inside of and whose files don't last there: /tmp, /var/tmp, /run or
// /dev (/dev/shm included); "" for any other. The folder itself isn't
// taken: a clone mounted over all of /tmp would hide the VM's own files.
func emptiedDir(dir string) string {
	for _, d := range []string{"/tmp", "/var/tmp", "/run", "/dev"} {
		if paths.Below(dir, d) {
			return d
		}
	}
	return ""
}

// keepClone mounts t's running VM's clone store at the folder's path
// (keepScript) when the VM is a --clone VM whose folder's path is in a
// folder it empties (emptiedDir), before anything reads or makes the
// clone. A clone made at the path itself, by devvm 0.2.1 and older, stays
// there, and the user is warned that it can be lost. Files at the path
// while the store holds the clone fail the start, naming both
// (clone_hidden), as do a mount that fails: a clone made or read at the
// path would be lost, or not the VM's work.
func (e clones) keepClone(ctx context.Context, t *target) error {
	dir := t.f.Dir
	in := emptiedDir(dir)
	if in == "" || !isClone(t.st) {
		return nil
	}
	out := &bounded{max: keepOutMax}
	err := t.exec(ctx, []string{"sh", "-c", keepScript, "sh", dir}, backend.ExecOpts{Stdout: out, Stderr: e.vmLog()})
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case err != nil:
		return backend.Logged(msg.CloneKeepFailed(dir, t.f.Name))
	}
	switch strings.TrimSpace(out.String()) {
	case keptMark:
		e.Warn(msg.CloneInEmptied(dir, in, t.f.Name))
	case hiddenMark:
		// The way out is ssh by the VM's name, whose entry a start
		// writes only after this: written now, for a VM that runs.
		hidden := msg.CloneHidden(dir, cloneStore, t.f.Name)
		if err := e.writeSSHConfig(ctx); err != nil {
			return hidden.Because(err)
		}
		return hidden
	}
	return nil
}
