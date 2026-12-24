package lima

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/daemon"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/platform"
	"github.com/devvmhq/devvm/internal/safefile"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/vmname"
)

// Lima's stop sends SIGINT to the process a VM's ha.pid names, and its
// stop --force and delete --force SIGKILL the processes that ha.pid and
// vz.pid name, in the VM's Lima folder: the hostagent's pid, and its
// driver's, which on vz is the hostagent itself. The hostagent writes them,
// and on macOS it runs in the VM's sandbox (seatbelt.go), which can't
// signal your processes but can write that folder: code from the VM that
// took the hostagent over could name any process of yours there, for
// devvm's limactl, which runs outside the sandbox, to signal.
//
// So on macOS devvm writes them itself before each of those commands
// (vmPIDs.pin), each locked with the user-immutable flag (chflags uchg),
// which the profile keeps the sandbox from taking off: the pid of the VM's
// hostagent (target), never what the files say, or nothing, which Lima
// signals nothing for. The hostagent is the process devvm recorded at the
// VM's start, by its pid and when it started (recordStart), while it still
// runs with Lima's hostagent's arguments for the VM; without the record,
// the oldest process with those arguments that started since the start
// recorded, as any other is one a sandbox started since, which may be
// another VM's. Once the command ends and the hostagent has gone, devvm
// takes its own files off (unpin), as Lima's own removal fails on the
// lock; a command that leaves it running fails. A start takes off what a
// stop that was cut short left locked (clear). All of that holds the VM's
// pid lock (lock), so no two devvms pin, take off or clear one VM's files
// at once. Between a pin and Lima's read, a hostagent that was taken over
// can still end itself and leave its pid to whatever process the system
// starts next, which it can't choose.
//
// On Linux nothing changes: the hostagent and QEMU run as you, unconfined
// but for QEMU's network and pins, so code that took either over could
// signal your processes itself, and the pid files give it nothing more.
type vmPIDs struct {
	*Lima
	vm vmname.VM
}

// hostagentExit is how long a stop waits, once Lima's command has ended,
// for the hostagent it signalled to be gone, as a process killed may take
// a moment to end.
const hostagentExit = 5 * time.Second

// files are the VM's pid files: ha.pid and vz.pid in its Lima folder.
func (p vmPIDs) files() []string {
	dir := p.Dirs.LimaVM(p.vm)
	return []string{filepath.Join(dir, "ha.pid"), filepath.Join(dir, "vz.pid")}
}

// lock holds the VM's pid lock (paths.PIDsLock) on macOS, for this devvm
// and cmds (holdVM), across a pin, the command and the unpin (run), and
// across clear and the start it comes before: a pin of another devvm's
// meanwhile would remove this one's files before it puts its own, and a
// process of the sandbox's could put one in that moment. It's taken
// before the instance's lock (instanceLock), never under it, and never
// held by limactl start, whose hostagent runs on. Elsewhere it holds
// nothing.
func (p vmPIDs) lock(ctx context.Context, cmds ...*exec.Cmd) (release func(), err error) {
	if p.OS != "darwin" {
		return func() {}, nil
	}
	return holdVM(ctx, p.Lima, paths.PIDsLock(p.Dirs, p.vm), p.vm, cmds...)
}

// hostagent is a process with the VM's hostagent's arguments: limactl
// hostagent --pidfile <the VM's ha.pid> … <vm>. Nothing outside every
// VM's sandbox runs with those but Lima's real hostagent for it, and a
// process in a sandbox that does is that sandbox's own, which a signal
// can't harm, though it may be another VM's.
func (p vmPIDs) hostagent() daemon.Proc {
	want := filepath.Join(paths.Physical(p.Dirs.LimaVM(p.vm)), "ha.pid")
	alive := func(pid int) bool { _, err := p.ProcessStart(pid); return err == nil }
	return daemon.Proc{PIDFile: p.haPIDFile(p.vm), Args: p.ProcessArgs, Signal: p.Signal, Alive: alive, Is: func(args []string) bool {
		return daemon.HasFlag(args, "hostagent", "--pidfile", want) && args[len(args)-1] == p.vm.String()
	}}
}

// hostagents are the processes with the VM's hostagent's arguments
// (hostagent), as the system lists them (Processes), each with when it
// started (ProcessStart); one whose start can't be read has ended.
func (p vmPIDs) hostagents() (map[int]string, error) {
	pids, err := p.Processes()
	if err != nil {
		return nil, err
	}
	h := p.hostagent()
	out := map[int]string{}
	for _, pid := range pids {
		if !h.Holds(pid) {
			continue
		}
		s, err := p.ProcessStart(pid)
		if _, ok := procTime(s); err != nil || !ok {
			continue
		}
		out[pid] = s
	}
	return out, nil
}

// runs reports whether pid still runs as the process that started at
// start (ProcessStart): a pid and its start name one process, whatever its
// arguments say now, as a process can rewrite its own.
func (p vmPIDs) runs(pid int, start string) bool {
	s, err := p.ProcessStart(pid)
	return err == nil && start != "" && s == start
}

// spawned is the VM's hostagent as devvm's own limactl start of it starts
// it, on macOS: a child, with the hostagent's arguments, of a child of
// devvm's with limactl start's for the VM (sandbox-exec runs limactl in
// its own process), which started at since or after, when devvm ran
// limactl start; the first of them, with when it started, or 0. Never what
// ha.pid says, nor any process another VM's sandbox started, which is no
// child of that limactl: a process the hostagent starts is its own child.
// Lima leaves the hostagent running as limactl start ends, after which
// it's no child of it, so it's watched for while limactl runs (watch).
func (p vmPIDs) spawned(since time.Time) (pid int, start string) {
	if p.OS != "darwin" {
		return 0, ""
	}
	pids, err := p.Processes()
	if err != nil {
		return 0, ""
	}
	parents := map[int]int{}
	starters := map[int]bool{}
	for _, n := range pids {
		ppid, err := p.ProcessParent(n)
		if err != nil {
			continue
		}
		parents[n] = ppid
		if args, err := p.ProcessArgs(n); err == nil && ppid == os.Getpid() && len(args) > 2 &&
			args[len(args)-1] == p.vm.String() && slices.Contains(args, "start") {
			starters[n] = true
		}
	}
	h := p.hostagent()
	var at time.Time
	for n, ppid := range parents {
		if !starters[ppid] || !h.Holds(n) {
			continue
		}
		s, err := p.ProcessStart(n)
		t, ok := procTime(s)
		if err != nil || !ok || t.Before(since.Truncate(time.Microsecond)) {
			continue
		}
		if pid == 0 || t.Before(at) || t.Equal(at) && n < pid {
			pid, start, at = n, s, t
		}
	}
	return pid, start
}

// watch watches for the VM's hostagent as limactl start starts it
// (spawned), every driverPoll, until it's found or done is closed, and
// once more then; got gives what it found.
func (p vmPIDs) watch(since time.Time, done <-chan struct{}) (got <-chan [2]string) {
	out := make(chan [2]string, 1)
	if p.OS != "darwin" {
		out <- [2]string{} // the record is ha.pid's there (recordStart)
		return out
	}
	go func() {
		for {
			pid, start := p.spawned(since)
			if pid != 0 {
				out <- [2]string{strconv.Itoa(pid), start}
				return
			}
			select {
			case <-done:
				pid, start := p.spawned(since)
				if pid == 0 {
					out <- [2]string{}
					return
				}
				out <- [2]string{strconv.Itoa(pid), start}
				return
			case <-time.After(driverPoll):
			}
		}
	}()
	return out
}

// procTime is a process's start as ProcessStart gives it on macOS,
// seconds and microseconds ("<sec>.<usec>").
func procTime(s string) (time.Time, bool) {
	sec, usec, ok := strings.Cut(s, ".")
	if !ok {
		return time.Time{}, false
	}
	a, err1 := strconv.ParseInt(sec, 10, 64)
	b, err2 := strconv.ParseInt(usec, 10, 64)
	if err1 != nil || err2 != nil {
		return time.Time{}, false
	}
	return time.Unix(a, b*int64(time.Microsecond)), true
}

// found is the VM's hostagent as find found it: the record it went by,
// the process (target, 0 for none) and when it started, and whether it
// went by the record alone (byRecord).
type found struct {
	rec      startRecord
	target   int
	start    string
	byRecord bool
}

// find finds the VM's hostagent. With a record of the hostagent devvm's
// start started (recordStart, spawned), it's that process, by its pid and
// start alone, while it runs. Once it has gone, it's the process ha.pid
// names, by its pid and start, while that has the hostagent's arguments,
// as for a VM started since outside devvm, whose hostagent wrote it;
// else none, as any other process with its arguments is one a sandbox
// started, which may be another VM's, and no other VM's sandbox writes
// this one's ha.pid. Either way a process it finds has this VM's
// hostagent's arguments, or did as it was recorded, so a signal to it
// harms nothing of yours. Otherwise, as for a VM an older devvm started,
// it's the process the record names while it has the hostagent's
// arguments, else the oldest with them (hostagents).
func (p vmPIDs) find() (found, error) {
	rec, err := readStartRecord(p.Dirs.VM(p.vm).Started())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return found{}, err
	}
	f := found{rec: rec}
	n, named := rec.pidOf()
	if named && rec.start != "" {
		f.byRecord = true
		if p.runs(n, rec.start) {
			f.target, f.start = n, rec.start
		} else if pid, start, ok := p.named(); ok {
			f.target, f.start = pid, start
		}
		return f, nil
	}
	hs, err := p.hostagents()
	if err != nil {
		return f, err
	}
	if s, ok := hs[n]; named && ok && !rec.unverified {
		f.target, f.start = n, s
		return f, nil
	}
	var at time.Time
	for pid, s := range hs {
		t, _ := procTime(s)
		if f.target == 0 || t.Before(at) || t.Equal(at) && pid < f.target {
			f.target, f.start, at = pid, s, t
		}
	}
	return f, nil
}

// named is the process the VM's ha.pid names (readPIDFile), with its
// start, while it runs with the VM's hostagent's arguments: a hostagent
// started outside devvm, or a process of the VM's own sandbox.
func (p vmPIDs) named() (pid int, start string, ok bool) {
	b, _, err := readPIDFile(p.haPIDFile(p.vm))
	if err != nil {
		return 0, "", false
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || n <= 0 || !p.hostagent().Holds(n) {
		return 0, "", false
	}
	s, err := p.ProcessStart(n)
	return n, s, err == nil
}

// running reports whether the VM still runs on the hostagent f found:
// by the record, that process alone, whatever its arguments say now;
// otherwise any process with the hostagent's arguments (hostagents), as
// any could be the one that runs the VM. A record with no start, an older
// devvm's, names a pid alone, which may be another process's by now, so
// only the arguments count then.
func (p vmPIDs) running(f found) (bool, error) {
	if f.byRecord {
		return f.target != 0 && p.runs(f.target, f.start), nil
	}
	hs, err := p.hostagents()
	return len(hs) > 0, err
}

// recorded reports whether the hostagent devvm's last start of the VM
// recorded, by its pid and start (find), still runs, on macOS: then the
// VM runs, whatever Lima's files make it say (list).
func (p vmPIDs) recorded() bool {
	if p.OS != "darwin" {
		return false
	}
	rec, err := readStartRecord(p.Dirs.VM(p.vm).Started())
	n, ok := rec.pidOf()
	return err == nil && ok && rec.start != "" && p.runs(n, rec.start)
}

// pinned is what a pin wrote: whether it wrote the files (held), the
// hostagent they name (found), and each file as it put it in place, which
// only an unpin of its own takes off.
type pinned struct {
	found
	held  bool
	files []os.FileInfo
}

// pin writes the VM's pid files anew as devvm's, locked: each holds the
// pid of its hostagent (target), or nothing when none runs. When a process
// in the sandbox keeps devvm from writing them in the VM's folder, devvm
// kills that hostagent itself (end), so the VM stops, and fails, naming
// the folder (pid_files_contested), or saying the VM may still run when it
// couldn't end it (pid_files_contested_running), as Lima's command then
// mustn't run; any other failure kills nothing. It does nothing off
// macOS, or for a VM with no folder. Its caller holds the pid lock (lock).
func (p vmPIDs) pin(ctx context.Context) (pinned, error) {
	var pn pinned
	if p.OS != "darwin" || !instanceDir(p.Dirs.LimaVM(p.vm)).there() {
		return pn, nil
	}
	h, err := p.find()
	if err != nil {
		return pn, err
	}
	pn.found = h
	life := ""
	if pn.target != 0 {
		life = pidLine(pn.target)
	}
	staging, err := newStaging(p.Dirs.Lima)
	if err != nil {
		return pn, err
	}
	defer func() { _ = removeStaging(staging) }()
	// A clone that fails once the hostagent's file is gone would leave the
	// VM running with none (pinFile), so cloning is tried in staging first.
	if err := platform.CreateLocked(filepath.Join(staging, "check"), staging, nil, nil); err != nil {
		return pn, err
	}
	if err := p.dropDriverPIDs(); err != nil {
		return pn, err
	}
	for _, f := range p.files() {
		contested, err := pinFile(f, staging, life)
		if contested {
			if p.end(ctx, pn.found) {
				return pn, msg.PIDFilesContested(p.Dirs.LimaVM(p.vm), p.vm).Because(err)
			}
			return pn, msg.PIDFilesContestedRunning(p.Dirs.LimaVM(p.vm), p.vm).Because(err)
		} else if err != nil {
			return pn, err
		}
		fi, err := os.Lstat(f)
		if err != nil {
			return pn, err
		}
		pn.files = append(pn.files, fi)
	}
	pn.held = true
	return pn, nil
}

// end kills the hostagent f found and waits up to hostagentExit for it
// to go, reporting whether it has: by the record, that process by its pid
// and start alone; otherwise the one with its arguments (daemon.Proc.Kill).
// It kills nothing when f found none.
func (p vmPIDs) end(ctx context.Context, f found) bool {
	switch {
	case f.target == 0:
		return false
	case f.byRecord:
		if !p.runs(f.target, f.start) || p.Signal(f.target, syscall.SIGKILL) != nil {
			return false
		}
	case !p.hostagent().Kill(f.target):
		return false
	}
	gone, err := p.waitGone(ctx, pinned{found: f, held: true})
	return err == nil && gone
}

// gone reports whether the hostagent pn named has gone (running).
func (p vmPIDs) gone(pn pinned) (bool, error) {
	if !pn.held {
		return true, nil
	}
	runs, err := p.running(pn.found)
	return !runs, err
}

// isDriverPID reports whether a file named name in a VM's Lima folder is
// one Lima's forced stop, its delete and its edit SIGKILL the pid of: an
// external driver's, *.drv.pid, in any case, as the folder's volume may
// tell no case apart. The profile keeps the sandbox from making one
// (seatbelt.go).
func isDriverPID(name string) bool {
	return len(name) >= len(".drv.pid") && strings.EqualFold(name[len(name)-len(".drv.pid"):], ".drv.pid")
}

// dropDriverPIDs removes every file of the VM's Lima folder that
// isDriverPID names, never following a link (unpinFile), on macOS: devvm's
// VMs run no external driver, so any such file is one a sandbox started
// with an older profile wrote. Its caller holds the pid lock (lock).
func (p vmPIDs) dropDriverPIDs() error {
	if p.OS != "darwin" {
		return nil
	}
	entries, err := os.ReadDir(p.Dirs.LimaVM(p.vm))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	for _, e := range entries {
		if !isDriverPID(e.Name()) || e.IsDir() {
			continue
		}
		if err := unpinFile(filepath.Join(p.Dirs.LimaVM(p.vm), e.Name())); err != nil {
			return err
		}
	}
	return nil
}

// waitGone is gone, waiting up to hostagentExit for it.
func (p vmPIDs) waitGone(ctx context.Context, pn pinned) (bool, error) {
	deadline := time.Now().Add(hostagentExit)
	for {
		gone, err := p.gone(pn)
		if err != nil || gone || !time.Now().Before(deadline) {
			return gone, err
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(driverPoll):
		}
	}
}

// unpin takes off, unlocked, each of the VM's pid files that is still the
// one pn put in place: what pin locked, which neither the hostagent nor
// Lima can remove. Its caller holds the pid lock (lock) and has seen the
// hostagent go (gone).
func (p vmPIDs) unpin(pn pinned) error {
	for i, f := range p.files() {
		if i >= len(pn.files) {
			break
		}
		if fi, err := os.Lstat(f); err != nil || !os.SameFile(fi, pn.files[i]) {
			continue
		}
		if err := unpinFile(f); err != nil {
			return err
		}
	}
	return nil
}

// clear, before a start of a VM that isn't running, takes off its pid
// files, the ones a stop cut short left locked, devvm's own, which the new
// hostagent couldn't write, and, while no hostagent of the VM's runs
// (running), any other, as Lima's start would signal what they name. Its
// caller holds the pid lock (lock), so none is another devvm's live pin.
// It does nothing off macOS.
func (p vmPIDs) clear() error {
	if p.OS != "darwin" {
		return nil
	}
	if err := p.dropDriverPIDs(); err != nil {
		return err
	}
	// With no hostagent of the VM's running, every pid file goes: Lima's
	// start SIGKILLs what vz.pid names when ha.pid's process has gone, and
	// an open VM's start runs outside any sandbox.
	f, err := p.find()
	if err != nil {
		return err
	}
	runs, err := p.running(f)
	if err != nil {
		return err
	}
	for _, f := range p.files() {
		if runs && !platform.IsLocked(f) {
			continue
		}
		if err := unpinFile(f); err != nil {
			return err
		}
	}
	return nil
}

// none reports whether no hostagent of the VM's runs (find, running), on
// macOS; false elsewhere, and when the system's list can't be read.
func (p vmPIDs) none() bool {
	if p.OS != "darwin" {
		return false
	}
	f, err := p.find()
	if err != nil {
		return false
	}
	runs, err := p.running(f)
	return err == nil && !runs
}

// edit runs cmd, a limactl edit of the VM, which SIGKILLs what any
// *.drv.pid in its folder names (isDriverPID), under its pid lock (lock)
// with those files gone first, then under its instance lock as step,
// failed when it fails (instanceLock.run).
func (p vmPIDs) edit(ctx context.Context, step msg.M, cmd *exec.Cmd, failed msg.M) error {
	release, err := p.lock(ctx, cmd)
	if err != nil {
		return err
	}
	defer release()
	if err := p.dropDriverPIDs(); err != nil {
		return err
	}
	return instanceLock(p).run(ctx, step, cmd, failed)
}

// run runs cmd, a limactl command that signals what the VM's pid files
// name, as step, with them pinned, then takes them off once the hostagent
// has gone (unpin). Its caller holds the pid lock (lock). ran is cmd's
// error, and pinned a pin's or an unpin's, or that the hostagent still
// runs: a pin that fails runs nothing.
func (p vmPIDs) run(ctx context.Context, step msg.M, cmd *exec.Cmd) (ran, pinned error) {
	pn, err := p.pin(ctx)
	if err != nil {
		return nil, err
	}
	ran = p.Runner.Run(ctx, step, cmd)
	switch gone, err := p.waitGone(ctx, pn); {
	case err != nil:
		return ran, err
	case !gone:
		return ran, fmt.Errorf("lima: %s: its hostagent still runs", p.vm)
	}
	return ran, p.unpin(pn)
}

// stop stops the VM with limactl stop and opts, as step, with its pid
// files pinned under its pid lock (run), which limactl holds too.
func (p vmPIDs) stop(ctx context.Context, step msg.M, opts ...string) error {
	cmd := p.limactl(ctx, append(append([]string{"stop"}, opts...), p.vm.String())...)
	release, err := p.lock(ctx, cmd)
	if err != nil {
		return err
	}
	defer release()
	ran, pinned := p.run(ctx, step, cmd)
	switch {
	case pinned != nil:
		if m, ok := errors.AsType[msg.M](pinned); ok && (m.ID() == "pid_files_contested" || m.ID() == "pid_files_contested_running") {
			return pinned
		}
		return msg.StopFailed(p.vm).Because(pinned)
	case ran != nil:
		return backend.Logged(msg.StopFailed(p.vm))
	}
	return nil
}

// pinsDir is the folder in Lima's home, on its volume, where devvm writes
// and locks a VM's pid files before it clones them into the VM's folder
// (platform.CreateLocked): one no VM's sandbox opens, which Lima lists as
// no instance, as its name starts with "_", as _disks' does. Each pin
// stages in a folder of its own there, named for devvm's pid.
func pinsDir(lima string) string { return filepath.Join(lima, "_devvm-pins") }

// newStaging makes a pin's own staging folder in pinsDir, after taking out
// the folders that devvms which have ended left, locked files and all.
func newStaging(lima string) (string, error) {
	dir := pinsDir(lima)
	if err := state.PrivateDir(dir); err != nil {
		return "", err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	for _, e := range entries {
		owner, _, _ := strings.Cut(e.Name(), "-")
		if pid, err := strconv.Atoi(owner); err == nil && daemon.Alive(pid) {
			continue
		}
		if err := removeStaging(filepath.Join(dir, e.Name())); err != nil {
			return "", err
		}
	}
	return os.MkdirTemp(dir, strconv.Itoa(os.Getpid())+"-")
}

// pidLine is a pid file's contents for pid, as Lima writes them.
func pidLine(pid int) string { return strconv.Itoa(pid) + "\n" }

// pidFileMax caps what devvm reads of a pid file: a pid and a newline,
// with room to spare.
const pidFileMax = 64

// readPIDFile opens the pid file at path, which the VM's sandbox can
// write, never through a link, never waiting on a FIFO, and reads it when
// it's at most pidFileMax bytes long (safefile), with what fstat said of
// it.
func readPIDFile(path string) ([]byte, os.FileInfo, error) {
	f, err := safefile.Open(path, safefile.Opts{})
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = f.Close() }()
	b, err := f.ReadAll(pidFileMax)
	return b, f.Info, err
}

// pinTries is how many times pinFile makes its file when a process of the
// sandbox's makes another in its place first.
const pinTries = 5

// pinFile makes the file at path hold life, written anew in place of
// whatever is there, a link, a FIFO or an empty folder removed and never
// followed, and locked from the moment it's there (platform.CreateLocked,
// staged in staging): a file that's only locked once it's there could
// already be open, and a process that has it open can still write it. It
// keeps the time of the file it replaces, as the VM's run ID is ha.pid's
// pid and time (Running), so a stop cut short leaves it. contested is
// whether what failed was the VM's folder: what's at path, which a folder
// with something in it is, never walked, or a file put back in its place
// each time, or a clone that failed once what was there had gone, which
// would leave the VM running with no pid file (pin checks cloning first).
func pinFile(path, staging, life string) (contested bool, err error) {
	was, _ := os.Lstat(path)
	for range pinTries {
		if err = unpinFile(path); err != nil {
			return true, err
		}
		err = platform.CreateLocked(path, staging, []byte(life), was)
		if !errors.Is(err, os.ErrExist) {
			return err != nil && was != nil, err
		}
	}
	return true, err
}

// unpinFile removes whatever is at path, a regular file of one hard link
// unlocked first (platform.Unlock, through the file it opened), and never
// what a link there leads to, nor what's in a folder there, which fails.
func unpinFile(path string) error {
	if f, err := safefile.Open(path, safefile.Opts{OneLink: true}); err == nil {
		err = platform.Unlock(f.File)
		_ = f.Close()
		if err != nil {
			return err
		}
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// removeStaging removes a pin's staging folder, or a stray file in
// pinsDir, with what it holds, which only devvm writes, unlocked first.
func removeStaging(path string) error {
	entries, _ := os.ReadDir(path)
	for _, e := range entries {
		if err := unpinFile(filepath.Join(path, e.Name())); err != nil {
			return err
		}
	}
	return unpinFile(path)
}
