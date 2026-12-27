package lima

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/platform"
	"github.com/devvmhq/devvm/internal/safefile"
	"github.com/devvmhq/devvm/internal/seatbelt"
	"github.com/devvmhq/devvm/internal/skiptest"
	"github.com/devvmhq/devvm/internal/vmname"
)

// pidVM is the VM the pid files' tests stop.
const pidVM vmname.VM = "devvm-p-0123456789abcd"

// pidNames are the names of a VM's pid files in its Lima folder.
func pidNames() []string { return []string{"ha.pid", "vz.pid"} }

// hostagentArgs are Lima's hostagent's arguments for vm on l, as ps
// shows them.
func hostagentArgs(l *Lima, vm vmname.VM) []string {
	dir := paths.Physical(l.Dirs.LimaVM(vm))
	return []string{"/opt/homebrew/bin/limactl", "hostagent", "--pidfile", filepath.Join(dir, "ha.pid"), "--socket", filepath.Join(dir, "ha.sock"), "--guestagent", "/opt/homebrew/share/lima/lima-guestagent.Linux-aarch64.gz", vm.String()}
}

// pidLima is the backend on host os with a running VM's folder, whose
// hostagent is this test's own process while hostagent says so.
func pidLima(t *testing.T, goos string) (l *Lima, f *fakeRunner, hostagent *atomic.Bool) {
	t.Helper()
	l, f, _ = testLima(t, goos)
	hostagent = &atomic.Bool{}
	hostagent.Store(true)
	l.ProcessArgs = func(pid int) ([]string, error) {
		if pid != os.Getpid() || !hostagent.Load() {
			return []string{"/bin/zsh"}, nil
		}
		return hostagentArgs(l, pidVM), nil
	}
	l.ProcessStart = func(pid int) (string, error) {
		if pid == os.Getpid() && !hostagent.Load() {
			return "", errors.New("ended")
		}
		return strconv.Itoa(pid) + ".000000", nil
	}
	if err := os.MkdirAll(l.Dirs.LimaVM(pidVM), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { unlockAll(t, l.Dirs.LimaVM(pidVM)) })
	f.out["limactl list --json"] = `{"name":"` + pidVM.String() + `","status":"Running","config":{}}`
	return l, f, hostagent
}

// runOf is startPinned's run of cmd, l's limactl start, through l's
// runner, as devvm's own start runs it.
func runOf(t *testing.T, l *Lima, cmd *exec.Cmd) func() error {
	t.Helper()
	return func() error { return l.Runner.Run(t.Context(), msg.M{}, cmd) }
}

// unlockAll takes the lock off the pid files a test left locked, so its
// folder can go.
func unlockAll(t *testing.T, dir string) {
	t.Helper()
	for _, n := range pidNames() {
		if err := unpinFile(filepath.Join(dir, n)); err != nil {
			t.Error(err)
		}
	}
}

// writeAt writes a test's file.
func writeAt(t *testing.T, path, s string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
}

// makeAt makes what at p: nothing for "", a link to victim, a FIFO, an
// empty folder or one with something in it, else a file that holds what.
func makeAt(t *testing.T, p, what, victim string) {
	t.Helper()
	var err error
	switch what {
	case "":
	case "link":
		err = os.Symlink(victim, p)
	case "fifo":
		err = syscall.Mkfifo(p, 0o600)
	case "folder":
		err = os.Mkdir(p, 0o700)
	case "full folder":
		err = os.MkdirAll(filepath.Join(p, "in"), 0o700)
	default:
		writeAt(t, p, what)
	}
	if err != nil {
		t.Fatal(err)
	}
}

// locked reports whether path can't be opened to write, as a locked file
// can't: on macOS alone, where a lock is a flag.
func locked(path string) bool {
	f, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NOFOLLOW, 0) //nolint:gosec // the test's own file, opened to see whether it can be written
	if err != nil {
		return true
	}
	_ = f.Close()
	return false
}

// pidFilesNow is what the VM's pid files hold, "not a regular file" for
// anything else, and whether both are locked.
func pidFilesNow(dir string) (map[string]string, bool) {
	got, all := map[string]string{}, true
	for _, n := range pidNames() {
		p := filepath.Join(dir, n)
		fi, err := os.Lstat(p)
		if err != nil || !fi.Mode().IsRegular() {
			got[n] = "not a regular file"
			continue
		}
		b, _ := os.ReadFile(p) //nolint:gosec // the test's own file
		got[n] = string(b)
		all = all && locked(p)
	}
	return got, all
}

// Whatever a VM's pid files hold when devvm stops it on macOS, Lima reads
// devvm's own, locked: the pid of the process that runs as its hostagent,
// found by its arguments, or nothing when none does, never what a link
// there leads to, never waiting on a FIFO. Once the hostagent has gone
// they're off.
func TestStopPinsPIDFiles(t *testing.T) {
	me := strconv.Itoa(os.Getpid()) + "\n"
	for _, c := range []struct {
		name   string
		ha, vz string // what the files hold: "link", "fifo" and "folder" make one
	}{
		{"the hostagent's", me, me},
		{"vz.pid naming another", me, "1\n"},
		{"vz.pid gone", me, ""},
		{"another process", "1\n", "1\n"},
		{"a link", "link", "link"},
		{"a FIFO", "fifo", "fifo"},
		{"a folder", "folder", "folder"},
		{"none", "", ""},
		{"no number", "x\n", "x\n"},
	} {
		for _, running := range []bool{true, false} {
			t.Run(c.name+", hostagent "+strconv.FormatBool(running), func(t *testing.T) {
				l, f, hostagent := pidLima(t, "darwin")
				hostagent.Store(running)
				dir := l.Dirs.LimaVM(pidVM)
				victim := filepath.Join(t.TempDir(), "victim")
				writeAt(t, victim, "mine\n")
				makeAt(t, filepath.Join(dir, "ha.pid"), c.ha, victim)
				makeAt(t, filepath.Join(dir, "vz.pid"), c.vz, victim)
				var during map[string]string
				var lockedDuring bool
				f.do = func(c call) {
					if c.line() == "limactl stop "+pidVM.String() {
						during, lockedDuring = pidFilesNow(dir)
						hostagent.Store(false) // Lima's stop ends it
					}
				}
				if err := l.Stop(t.Context(), pidVM); err != nil {
					t.Fatal(err)
				}
				if during == nil {
					t.Fatalf("no stop, calls %q", f.lines())
				}
				want := ""
				if running {
					want = me
				}
				for _, n := range pidNames() {
					if during[n] != want {
						t.Errorf("%s as Lima read it: %q, want %q", n, during[n], want)
					}
					if _, err := os.Lstat(filepath.Join(dir, n)); !errors.Is(err, os.ErrNotExist) {
						t.Errorf("%s after the stop: %v, want it gone", n, err)
					}
				}
				if runtime.GOOS == "darwin" && !lockedDuring {
					t.Error("the pid files weren't locked as Lima read them")
				}
				if b, err := os.ReadFile(victim); err != nil || string(b) != "mine\n" { //nolint:gosec // the test's own file
					t.Errorf("the link's target: %q, %v", b, err)
				}
				if left, err := os.ReadDir(pinsDir(l.Dirs.Lima)); err != nil || len(left) > 0 {
					t.Errorf("left in the staging folder: %v, %v", left, err)
				}
			})
		}
	}
}

// With several processes that have the VM's hostagent's arguments, such
// as a copy another VM's sandbox started, Lima's stop reads the one the
// VM's start recorded, by its pid and when it started, and none once that
// one has gone, whatever else has its arguments; an older devvm's record
// without a start still names it, and without a record the oldest. devvm
// kills none of them.
func TestStopPinsTheRecordedHostagent(t *testing.T) {
	me, parent := os.Getpid(), os.Getppid()
	both := []int{me, parent}
	at := func(pid int) string { return strconv.Itoa(pid) + ".000000" }
	for _, c := range []struct {
		name   string
		record string // the start's record; "" for none
		want   int    // 0 for none
	}{
		{"recorded", strconv.Itoa(me) + " 1 " + at(me) + "\n", me},
		{"recorded with another start", strconv.Itoa(me) + " 1 1.000000\n", 0},
		{"an older devvm's record", strconv.Itoa(me) + " 1\n", me},
		{"the recorded one gone", "999999999 1 " + at(max(me, parent)) + "\n", 0},
		{"the recorded one gone, ha.pid naming one started since", "999999999 1 " + at(1) + "\n" + "ha " + strconv.Itoa(parent), parent},
		{"none", "", min(me, parent)},
	} {
		t.Run(c.name, func(t *testing.T) {
			l, f, _ := pidLima(t, "darwin")
			if rec, ha, ok := strings.Cut(c.record, "ha "); ok { // a hostagent started outside devvm wrote ha.pid
				c.record = rec
				writeAt(t, filepath.Join(l.Dirs.LimaVM(pidVM), "ha.pid"), ha+"\n")
			}
			var gone atomic.Bool
			l.Processes = func() ([]int, error) { return both, nil }
			l.ProcessArgs = func(int) ([]string, error) {
				if gone.Load() {
					return []string{"/bin/zsh"}, nil
				}
				return hostagentArgs(l, pidVM), nil
			}
			l.ProcessStart = func(pid int) (string, error) {
				if gone.Load() || pid == 999999999 {
					return "", errors.New("ended")
				}
				return at(pid), nil
			}
			l.Signal = func(pid int, sig syscall.Signal) error {
				t.Errorf("signal %v to %d", sig, pid)
				return nil
			}
			if c.record != "" {
				if err := os.MkdirAll(l.Dirs.VM(pidVM).Run(), 0o700); err != nil {
					t.Fatal(err)
				}
				writeAt(t, l.Dirs.VM(pidVM).Started(), c.record)
			}
			var during map[string]string
			f.do = func(cl call) {
				if cl.line() == "limactl stop "+pidVM.String() {
					during, _ = pidFilesNow(l.Dirs.LimaVM(pidVM))
					gone.Store(true)
				}
			}
			if err := l.Stop(t.Context(), pidVM); err != nil {
				t.Fatal(err)
			}
			want := ""
			if c.want != 0 {
				want = pidLine(c.want)
			}
			for _, n := range pidNames() {
				if during[n] != want {
					t.Errorf("%s as Lima read it: %q, want %q", n, during[n], want)
				}
			}
		})
	}
}

// A pin keeps the time of the ha.pid it replaces, which with its pid is
// the VM's run ID (Running), so a stop cut short leaves the ID as it was.
func TestPinKeepsTheRunID(t *testing.T) {
	l, _, _ := pidLima(t, "darwin")
	ha := filepath.Join(l.Dirs.LimaVM(pidVM), "ha.pid")
	writeAt(t, ha, strconv.Itoa(os.Getpid())+"\n")
	before, err := l.Running(t.Context(), pidVM)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := (vmPIDs{l, pidVM}).pin(t.Context()); err != nil {
		t.Fatal(err)
	}
	if after, err := l.Running(t.Context(), pidVM); err != nil || after.ID != before.ID {
		t.Errorf("the run ID %q, was %q (%v)", after.ID, before.ID, err)
	}
}

// A stop that leaves the hostagent running fails, never saying the VM
// stopped, and leaves its pid files pinned, locked, which the next stop
// pins again; once a stop ends it, they're off.
func TestPinnedWhileTheHostagentRuns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l, f, hostagent := pidLima(t, "darwin")
		me := strconv.Itoa(os.Getpid()) + "\n"
		dir := l.Dirs.LimaVM(pidVM)
		for range 2 {
			if err := l.Stop(t.Context(), pidVM); msg.NamesOf(err) != "stop_failed vm="+pidVM.String() {
				t.Fatalf("a stop that left it running: %v", err)
			}
			got, all := pidFilesNow(dir)
			for _, n := range pidNames() {
				if got[n] != me {
					t.Errorf("%s: %q", n, got[n])
				}
			}
			if runtime.GOOS == "darwin" && !all {
				t.Error("not locked")
			}
		}
		f.do = func(c call) {
			if c.line() == "limactl stop "+pidVM.String() {
				hostagent.Store(false)
			}
		}
		if err := l.Stop(t.Context(), pidVM); err != nil {
			t.Fatal(err)
		}
		for _, n := range pidNames() {
			if _, err := os.Lstat(filepath.Join(dir, n)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("%s once the hostagent's gone: %v", n, err)
			}
		}
	})
}

// The hostagent a start records is the child of devvm's own limactl
// start with the hostagent's arguments, by its pid and start: never what
// ha.pid names, nor a copy that another VM's sandbox or the hostagent
// itself started, which is no child of that limactl, nor one that started
// before the start.
func TestSpawnedHostagent(t *testing.T) {
	const limactl, agent, decoy, older, other = 101, 102, 103, 104, 105
	l, _, _ := pidLima(t, "darwin")
	parents := map[int]int{limactl: os.Getpid(), agent: limactl, decoy: agent, older: limactl, other: 1}
	starts := map[int]string{agent: "1600000000.000000", decoy: "1599999999.000000", older: "1000000000.000000", other: "1500000001.000000"}
	l.Processes = func() ([]int, error) { return []int{other, decoy, older, agent, limactl}, nil }
	l.ProcessParent = func(pid int) (int, error) { return parents[pid], nil }
	l.ProcessArgs = func(pid int) ([]string, error) {
		if pid == limactl {
			return []string{"/opt/homebrew/bin/limactl", "start", "--tty=false", pidVM.String()}, nil
		}
		return hostagentArgs(l, pidVM), nil
	}
	l.ProcessStart = func(pid int) (string, error) { return starts[pid], nil }
	l.Signal = func(pid int, _ syscall.Signal) error { t.Errorf("signal to %d", pid); return nil }
	writeAt(t, filepath.Join(l.Dirs.LimaVM(pidVM), "ha.pid"), pidLine(decoy))
	if pid, start := (vmPIDs{l, pidVM}).spawned(time.Unix(1_500_000_000, 0)); pid != agent || start != starts[agent] {
		t.Errorf("spawned: %d %q, want %d", pid, start, agent)
	}
	parents[agent] = 1 // limactl start has ended
	if pid, _ := (vmPIDs{l, pidVM}).spawned(time.Unix(1_500_000_000, 0)); pid != 0 {
		t.Errorf("spawned once limactl has ended: %d", pid)
	}
}

// Another VM's sandbox can run copies of a VM's hostagent's arguments
// before the VM starts, as Lima's home lists every VM. With the start's
// record, a stop signals the recorded hostagent and not the older copy;
// and a stop that signals only a copy, with no record to go by, fails
// while the real one runs.
func TestStopWithCopiesOfTheHostagent(t *testing.T) {
	me, copied := os.Getpid(), os.Getppid()
	for _, recorded := range []bool{true, false} {
		t.Run("recorded "+strconv.FormatBool(recorded), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l, f, _ := pidLima(t, "darwin")
				var ended sync.Map
				l.Processes = func() ([]int, error) { return []int{me, copied}, nil }
				l.ProcessArgs = func(pid int) ([]string, error) {
					if _, ok := ended.Load(pid); ok {
						return []string{"/bin/zsh"}, nil
					}
					return hostagentArgs(l, pidVM), nil
				}
				l.ProcessStart = func(pid int) (string, error) {
					if _, ok := ended.Load(pid); ok {
						return "", errors.New("ended")
					}
					if pid == copied {
						return "1000000000.000000", nil // before the start
					}
					return "1600000000.000000", nil
				}
				l.Signal = func(pid int, _ syscall.Signal) error { t.Errorf("devvm signalled %d", pid); return nil }
				dir := l.Dirs.LimaVM(pidVM)
				writeAt(t, filepath.Join(dir, "ha.pid"), strconv.Itoa(me)+"\n")
				if err := os.MkdirAll(l.Dirs.VM(pidVM).Run(), 0o700); err != nil {
					t.Fatal(err)
				}
				if recorded {
					if err := l.recordStart(pidVM, backend.NetProxy, [2]string{strconv.Itoa(me), "1600000000.000000"}); err != nil {
						t.Fatal(err)
					}
					if b, _ := os.ReadFile(l.Dirs.VM(pidVM).Started()); string(b) != strconv.Itoa(me)+" 1 1600000000.000000\n" {
						t.Errorf("the record: %q", b)
					}
				}
				var read string
				f.do = func(c call) { // Lima's stop ends what ha.pid names
					if c.line() == "limactl stop "+pidVM.String() {
						got, _ := pidFilesNow(dir)
						read = got["ha.pid"]
						if pid, err := strconv.Atoi(strings.TrimSpace(read)); err == nil {
							ended.Store(pid, true)
						}
					}
				}
				err := l.Stop(t.Context(), pidVM)
				switch {
				case recorded && (err != nil || read != strconv.Itoa(me)+"\n"):
					t.Errorf("stop: %v, ha.pid as Lima read it %q, want the recorded hostagent's", err, read)
				case !recorded && msg.NamesOf(err) != "stop_failed vm="+pidVM.String():
					t.Errorf("a stop that left the hostagent running: %v (ha.pid read %q)", err, read)
				}
			})
		})
	}
}

// Two devvms stopping one VM at once take turns (vmPIDs.lock): the
// second's pin never takes the first's files off while the first's limactl
// reads them, so a process of the sandbox's can't put its own there.
func TestConcurrentStopsTakeTurns(t *testing.T) {
	if runtime.GOOS != "darwin" {
		skiptest.Skip(t, skiptest.NotOS("darwin"), "it locks pid files, which devvm does on macOS alone")
	}
	l, f, hostagent := pidLima(t, "darwin")
	ha := filepath.Join(l.Dirs.LimaVM(pidVM), "ha.pid")
	const victim = "424242\n"
	var victims atomic.Int64
	var other sync.WaitGroup
	var first atomic.Bool
	f.do = func(c call) {
		if !strings.HasPrefix(c.line(), "limactl stop") || !first.CompareAndSwap(false, true) {
			return
		}
		done := make(chan struct{})
		var sandbox sync.WaitGroup
		sandbox.Go(func() { // a file of its own whenever none is there
			for {
				select {
				case <-done:
					return
				default:
				}
				if w, err := os.OpenFile(ha, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600); err == nil { //nolint:gosec // the test's own file
					_, _ = w.WriteString(victim)
					_ = w.Close()
				}
			}
		})
		other.Go(func() { _ = (vmPIDs{l, pidVM}).stop(t.Context(), msg.M{}, "--force") })
		for end := time.Now().Add(300 * time.Millisecond); time.Now().Before(end); {
			if b, err := os.ReadFile(ha); err == nil && string(b) == victim { //nolint:gosec // the test's own file
				victims.Add(1)
			}
		}
		close(done)
		sandbox.Wait()
		hostagent.Store(false)
	}
	_ = l.Stop(t.Context(), pidVM)
	other.Wait()
	_ = os.Remove(ha)
	if n := victims.Load(); n > 0 {
		t.Errorf("the first stop's limactl read the sandbox's ha.pid %d times", n)
	}
}

// An unpin takes off only the files its own pin put in place: once
// another pin has put its own there, they stay.
func TestUnpinOnlyItsOwn(t *testing.T) {
	if runtime.GOOS != "darwin" {
		skiptest.Skip(t, skiptest.NotOS("darwin"), "it locks pid files, which devvm does on macOS alone")
	}
	l, _, hostagent := pidLima(t, "darwin")
	p := vmPIDs{l, pidVM}
	mine, err := p.pin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.pin(t.Context()); err != nil { // another devvm's, whose limactl reads them
		t.Fatal(err)
	}
	hostagent.Store(false)
	if err := p.unpin(mine); err != nil {
		t.Fatal(err)
	}
	if got, all := pidFilesNow(l.Dirs.LimaVM(pidVM)); got["ha.pid"] != pidLine(os.Getpid()) || !all {
		t.Errorf("the other pin's files: %v, locked %v", got, all)
	}
}

// A start's clear and limactl start wait for a stop that holds the VM's
// pid lock, so the clear never takes off that stop's pinned files.
func TestStartWaitsForAStopsPin(t *testing.T) {
	if runtime.GOOS != "darwin" {
		skiptest.Skip(t, skiptest.NotOS("darwin"), "it locks pid files, which devvm does on macOS alone")
	}
	synctest.Test(t, func(t *testing.T) {
		l, f, _ := pidLima(t, "darwin")
		p := vmPIDs{l, pidVM}
		release, err := p.lock(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.pin(t.Context()); err != nil {
			t.Fatal(err)
		}
		cmd := l.limactl(t.Context(), "start", "--tty=false", pidVM.String())
		started := make(chan error, 1)
		go func() {
			_, err := l.startPinned(t.Context(), pidVM, runOf(t, l, cmd), backend.NetProxy, time.Now())
			started <- err
		}()
		time.Sleep(time.Minute) // the bubble's clock: the start waits on the lock throughout
		synctest.Wait()
		if got, all := pidFilesNow(l.Dirs.LimaVM(pidVM)); got["ha.pid"] != pidLine(os.Getpid()) || !all {
			t.Errorf("the stop's pin while it held the lock: %v, locked %v", got, all)
		}
		if slices.Contains(f.lines(), "limactl start --tty=false "+pidVM.String()) {
			t.Error("limactl start ran while the stop held the lock")
		}
		release()
		if err := <-started; err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(filepath.Join(l.Dirs.LimaVM(pidVM), "ha.pid")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the pin left once the start had its turn: %v", err)
		}
	})
}

// devvm's own reads of ha.pid, which the VM's sandbox can write, never
// follow a link there nor wait on a FIFO: the start's record, which reads
// it on Linux alone, and Running fail at once.
func TestPIDFileReads(t *testing.T) {
	for _, what := range []string{"fifo", "link"} {
		t.Run(what, func(t *testing.T) {
			l, _, _ := pidLima(t, "linux")
			victim := filepath.Join(t.TempDir(), "victim")
			writeAt(t, victim, strconv.Itoa(os.Getpid())+"\n")
			makeAt(t, filepath.Join(l.Dirs.LimaVM(pidVM), "ha.pid"), what, victim)
			if err := os.MkdirAll(l.Dirs.VM(pidVM).Run(), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := l.recordStart(pidVM, backend.NetProxy, [2]string{}); !errors.Is(err, safefile.ErrNotRegular) {
				t.Errorf("the record: %v", err)
			}
			for _, goos := range []string{"linux", "darwin"} {
				l.OS = goos
				if _, err := l.Running(t.Context(), pidVM); !errors.Is(err, safefile.ErrNotRegular) {
					t.Errorf("Running on %s: %v", goos, err)
				}
			}
		})
	}
}

// The commands that ask, in a terminal, to start a stopped VM get
// --start=false after their name, whatever options come first.
func TestNoStart(t *testing.T) {
	for _, c := range []struct{ args, want []string }{
		{[]string{"shell", "vm"}, []string{"shell", "--start=false", "vm"}},
		{[]string{"--log-level", "debug", "edit", "vm"}, []string{"--log-level", "debug", "edit", "--start=false", "vm"}},
		{[]string{"clone", "a", "b"}, []string{"clone", "--start=false", "a", "b"}},
		{[]string{"rename", "a", "b"}, []string{"rename", "--start=false", "a", "b"}},
		{[]string{"list"}, []string{"list"}},
		{[]string{"--version"}, []string{"--version"}},
	} {
		if got := noStart(c.args); !slices.Equal(got, c.want) {
			t.Errorf("%q: %q, want %q", c.args, got, c.want)
		}
	}
}

// devvm limactl refuses on macOS the commands that signal what a VM's pid
// files name, however their options come.
func TestSignalsPIDs(t *testing.T) {
	for _, c := range []struct {
		args []string
		want bool
	}{
		{[]string{"stop", "vm"}, true},
		{[]string{"--log-level", "debug", "stop", "-f", "vm"}, true},
		{[]string{"restart", "vm"}, true},
		{[]string{"factory-reset", "vm"}, true},
		{[]string{"delete", "-f", "vm"}, true},
		{[]string{"rm", "--force", "vm"}, true},
		{[]string{"-f", "remove", "vm"}, true},
		{[]string{"delete", "-yf", "vm"}, true},
		{[]string{"delete", "--force=1", "vm"}, true},
		{[]string{"delete", "--force=false", "vm"}, false},
		{[]string{"delete", "vm"}, false},
		// A -h may be another option's value, so help exempts nothing.
		{[]string{"stop", "--help"}, true},
		{[]string{"restart", "--force", "--tty=false", "--mount", "-h", "vm"}, true},
		{[]string{"help", "stop"}, false},
		{[]string{"list", "--help"}, false},
		// An option before the command that isn't the root's could take the
		// next word as its value, hiding the command.
		{[]string{"--image-variant", "list", "start", "vm"}, true},
		{[]string{"--log-level=debug", "--debug", "-y", "--tty=false", "list"}, false},
		{[]string{"-v"}, false},
		{[]string{"list"}, false},
		{[]string{"shell", "vm", "stop"}, false},
		// A start is devvm limactl's own (planStart), but a --start of a
		// command that has none of devvm's.
		{[]string{"start", "vm"}, false},
		{[]string{"shell", "--start", "vm"}, false},
		{[]string{"clone", "--start=true", "vm", "w"}, false},
		{[]string{"info", "--start", "vm"}, true},
		{[]string{"--start", "list"}, true},
		{[]string{"edit", "--start=false", "vm"}, false},
		{[]string{"edit", "vm", "--set", ".cpus = 2"}, false},
		{[]string{"menu"}, true},
		{[]string{"snapshot", "create", "vm"}, true},
		{[]string{"start-at-login", "vm"}, true},
		{[]string{"--version"}, false},
		{nil, false},
	} {
		if _, got := signalsPIDs(c.args); got != c.want {
			t.Errorf("%q: %v, want %v", c.args, got, c.want)
		}
	}
}

// killRecorder has l's Signal record each pid it's sent SIGKILL, and the
// hostagent stop running once it is.
func killRecorder(t *testing.T, l *Lima, hostagent *atomic.Bool) *[]int {
	t.Helper()
	var killed []int
	l.Signal = func(pid int, sig syscall.Signal) error {
		if sig != syscall.SIGKILL {
			t.Errorf("signal %v to %d", sig, pid)
		}
		killed = append(killed, pid)
		hostagent.Store(false)
		return nil
	}
	return &killed
}

// Before a start of a VM that isn't running, the pid files a stop cut
// short left locked are taken off, whatever runs, while Lima's own,
// unlocked, which another start may be writing, stay; nothing is killed.
func TestClearPIDs(t *testing.T) {
	if runtime.GOOS != "darwin" {
		skiptest.Skip(t, skiptest.NotOS("darwin"), "it locks pid files, which devvm does on macOS alone")
	}
	l, _, _ := pidLima(t, "darwin")
	l.Signal = func(pid int, sig syscall.Signal) error { t.Errorf("signal %v to %d", sig, pid); return nil }
	dir := l.Dirs.LimaVM(pidVM)
	staging, err := newStaging(l.Dirs.Lima)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = removeStaging(staging) }()
	if _, err := pinFile(filepath.Join(dir, "ha.pid"), staging, "1\n"); err != nil {
		t.Fatal(err)
	}
	writeAt(t, filepath.Join(dir, "vz.pid"), "1\n")
	if err := (vmPIDs{l, pidVM}).clear(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "ha.pid")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the locked ha.pid: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "vz.pid")); err != nil {
		t.Errorf("Lima's own vz.pid: %v", err)
	}
}

// A process of the sandbox's that keeps devvm from writing the pid files,
// as a folder with something in it there does, gets the hostagent killed
// by devvm itself, Lima's stop not run, and the folder named, its
// contents never walked.
func TestStopContestedPIDFiles(t *testing.T) {
	l, f, hostagent := pidLima(t, "darwin")
	killed := killRecorder(t, l, hostagent)
	dir := l.Dirs.LimaVM(pidVM)
	makeAt(t, filepath.Join(dir, "ha.pid"), "full folder", "")
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Join(dir, "ha.pid")) }) // before unlockAll's
	err := l.Stop(t.Context(), pidVM)
	if got := msg.NamesOf(err); got != "pid_files_contested dir="+dir+" vm="+pidVM.String() {
		t.Errorf("stop: %q", got)
	}
	if len(*killed) != 1 || (*killed)[0] != os.Getpid() {
		t.Errorf("killed %v", *killed)
	}
	if slices.Contains(f.lines(), "limactl stop "+pidVM.String()) {
		t.Error("Lima's stop ran")
	}
	if _, err := os.Stat(filepath.Join(dir, "ha.pid", "in")); err != nil {
		t.Errorf("the folder's contents: %v", err)
	}
}

// Each pin stages in a folder of its own, which it removes: what a devvm
// that has ended left in its own goes, locked files and all, at the next
// pin, while a running devvm's stays.
func TestPinStaging(t *testing.T) {
	l, _, _ := pidLima(t, "darwin")
	pins := pinsDir(l.Dirs.Lima)
	gone, live := filepath.Join(pins, "999999999-left"), filepath.Join(pins, strconv.Itoa(os.Getppid())+"-busy")
	for _, d := range []string{gone, live} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := platform.CreateLocked(filepath.Join(d, "pin.x"), t.TempDir(), []byte("1\n"), nil); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = removeStaging(d) })
	}
	if _, err := (vmPIDs{l, pidVM}).pin(t.Context()); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(pins)
	if err != nil || len(entries) != 1 || entries[0].Name() != filepath.Base(live) {
		t.Errorf("staging: %v, %v", entries, err)
	}
}

// On Linux a stop leaves the pid files to Lima as the hostagent wrote them.
func TestStopOnLinuxPinsNothing(t *testing.T) {
	l, f, _ := pidLima(t, "linux")
	dir := l.Dirs.LimaVM(pidVM)
	writeAt(t, filepath.Join(dir, "ha.pid"), "1\n")
	var during string
	f.do = func(c call) {
		if c.line() == "limactl stop "+pidVM.String() {
			b, _ := os.ReadFile(filepath.Join(dir, "ha.pid")) //nolint:gosec // the test's own file
			during = string(b)
		}
	}
	if err := l.Stop(t.Context(), pidVM); err != nil {
		t.Fatal(err)
	}
	if during != "1\n" {
		t.Errorf("ha.pid as Lima read it: %q", during)
	}
}

// The hostagent is told by its arguments: Lima's hostagent with this VM's
// ha.pid and name, and nothing else.
func TestHostagentArgs(t *testing.T) {
	l, _, _ := testLima(t, "darwin")
	other := vmname.VM("devvm-q-0123456789abcd")
	good := hostagentArgs(l, pidVM)
	for _, c := range []struct {
		name string
		args []string
		want bool
	}{
		{"Lima's", good, true},
		{"another VM's", hostagentArgs(l, other), false},
		{"another VM's name", append(slices.Clone(good[:len(good)-1]), other.String()), false},
		{"not the hostagent", append([]string{good[0], "start"}, good[2:]...), false},
		{"its pid file elsewhere", []string{good[0], "hostagent", "--pidfile", "/tmp/ha.pid", pidVM.String()}, false},
		{"no pid file", []string{good[0], "hostagent", pidVM.String()}, false},
		{"none", nil, false},
	} {
		if got := (vmPIDs{l, pidVM}).hostagent().Is(c.args); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// A hostagent can rewrite its own arguments, so the one devvm's start
// recorded stays the VM's by its pid and start alone: Lima's stop still
// reads its pid, and a stop that leaves it running fails.
func TestStopWithRewrittenArguments(t *testing.T) {
	me := os.Getpid()
	for _, c := range []struct {
		name          string
		limaEndsIt    bool
		wantStopFails bool
	}{
		{"stopped", true, false},
		{"left running", false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l, f, hostagent := pidLima(t, "darwin")
				var rewritten atomic.Bool
				l.ProcessArgs = func(pid int) ([]string, error) {
					if pid != me || rewritten.Load() || !hostagent.Load() {
						return []string{"/bin/zsh"}, nil
					}
					return hostagentArgs(l, pidVM), nil
				}
				l.ProcessStart = func(int) (string, error) {
					if !hostagent.Load() {
						return "", errors.New("ended")
					}
					return "1600000000.000000", nil
				}
				dir := l.Dirs.LimaVM(pidVM)
				writeAt(t, filepath.Join(dir, "ha.pid"), pidLine(me))
				if err := os.MkdirAll(l.Dirs.VM(pidVM).Run(), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := l.recordStart(pidVM, backend.NetProxy, [2]string{strconv.Itoa(me), "1600000000.000000"}); err != nil {
					t.Fatal(err)
				}
				rewritten.Store(true)
				var read string
				f.do = func(cl call) {
					if cl.line() == "limactl stop "+pidVM.String() {
						got, _ := pidFilesNow(dir)
						read = got["ha.pid"]
						if c.limaEndsIt {
							hostagent.Store(false)
						}
					}
				}
				err := l.Stop(t.Context(), pidVM)
				if read != pidLine(me) {
					t.Errorf("ha.pid as Lima read it: %q, want %q", read, pidLine(me))
				}
				if fails := msg.NamesOf(err) == "stop_failed vm="+pidVM.String(); fails != c.wantStopFails || !fails && err != nil {
					t.Errorf("stop: %v, want it to fail %v", err, c.wantStopFails)
				}
			})
		})
	}
}

// Lima's forced stop, its delete and its edit SIGKILL what any *.drv.pid
// in a VM's folder names, so devvm removes every such file, in any case,
// never following a link, before each of those and before a start.
func TestDriverPIDFiles(t *testing.T) {
	for _, c := range []struct {
		name, line string
		run        func(t *testing.T, l *Lima) error
	}{
		{"stop", "limactl stop --force " + pidVM.String(), func(t *testing.T, l *Lima) error {
			return l.stop(t.Context(), pidVM, "--force")
		}},
		{"edit", "limactl edit --tty=false " + pidVM.String() + " --set .cpus = 2", func(t *testing.T, l *Lima) error {
			return l.edit(t.Context(), pidVM, "--set", ".cpus = 2")
		}},
		{"start", "limactl start --tty=false " + pidVM.String(), func(t *testing.T, l *Lima) error {
			cmd := l.limactl(t.Context(), "start", "--tty=false", pidVM.String())
			_, err := l.startPinned(t.Context(), pidVM, runOf(t, l, cmd), backend.NetProxy, time.Now())
			return err
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			l, f, hostagent := pidLima(t, "darwin")
			dir := l.Dirs.LimaVM(pidVM)
			victim := filepath.Join(t.TempDir(), "victim")
			writeAt(t, victim, "mine\n")
			for _, n := range []string{"x.drv.pid", "Y.DRV.PID"} {
				writeAt(t, filepath.Join(dir, n), "1\n")
			}
			makeAt(t, filepath.Join(dir, "l.drv.pid"), "link", victim)
			var left []string
			f.do = func(cl call) {
				if cl.line() == c.line {
					left, _ = filepath.Glob(filepath.Join(dir, "*.[dD][rR][vV].[pP][iI][dD]"))
					hostagent.Store(false)
				}
			}
			if err := c.run(t, l); err != nil {
				t.Fatal(err)
			}
			if left == nil && !slices.Contains(f.lines(), c.line) {
				t.Fatalf("no %q in %q", c.line, f.lines())
			}
			if len(left) > 0 {
				t.Errorf("as Lima ran: %q", left)
			}
			if b, err := os.ReadFile(victim); err != nil || string(b) != "mine\n" { //nolint:gosec // the test's own file
				t.Errorf("the link's target: %q, %v", b, err)
			}
		})
	}
}

// Before a limactl command of the user's on macOS, every VM's *.drv.pid
// goes, but a VM whose pid lock another devvm holds is left to it; start
// records stay, a dead one too, which says no hostagent runs.
func TestForLimactl(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		skiptest.Skip(t, skiptest.NotOS("darwin").And(skiptest.NotOS("linux")), "it needs a process's start time, which devvm reads on macOS and Linux alone")
	}
	d := sandboxDirs(t)
	live, _ := platform.ProcessStart(os.Getpid())
	vms := map[vmname.VM]string{ // each VM's record
		"devvm-a-0123456789aaaa": "999999999 1 1.000000\n",
		"devvm-b-0123456789bbbb": strconv.Itoa(os.Getpid()) + " 1 " + live + "\n",
		"devvm-c-0123456789cccc": "999999999 1 1.000000\n",
	}
	for vm, rec := range vms {
		if err := os.MkdirAll(d.LimaVM(vm), 0o700); err != nil {
			t.Fatal(err)
		}
		writeAt(t, filepath.Join(d.LimaVM(vm), "x.drv.pid"), "1\n")
		if err := os.MkdirAll(d.VM(vm).Run(), 0o700); err != nil {
			t.Fatal(err)
		}
		writeAt(t, d.VM(vm).Started(), rec)
	}
	if err := os.MkdirAll(d.Run(), 0o700); err != nil {
		t.Fatal(err)
	}
	release, ok, err := platform.TryLockFile(paths.PIDsLock(d, "devvm-c-0123456789cccc"))
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	defer release()
	if err := forLimactl(d); err != nil {
		t.Fatal(err)
	}
	for vm, want := range map[vmname.VM][2]bool{ // the driver file stays, the record stays
		"devvm-a-0123456789aaaa": {false, true},
		"devvm-b-0123456789bbbb": {false, true},
		"devvm-c-0123456789cccc": {true, true},
	} {
		_, drv := os.Lstat(filepath.Join(d.LimaVM(vm), "x.drv.pid"))
		_, rec := os.Lstat(d.VM(vm).Started())
		if (drv == nil) != want[0] || (rec == nil) != want[1] {
			t.Errorf("%s: the driver file %v, the record %v, want them kept %v", vm, drv, rec, want)
		}
	}
}

// A hostagent that was taken over can make Lima list its VM as stopped,
// by a dead pid in its ha.pid; while the hostagent devvm's start recorded
// runs, by its pid and start, devvm lists the VM as Broken, so its stop is
// a forced one, pinned to that hostagent.
func TestStopWhenLimaSaysStopped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l, f, hostagent := pidLima(t, "darwin")
		me := os.Getpid()
		if err := os.MkdirAll(l.Dirs.VM(pidVM).Run(), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := l.recordStart(pidVM, backend.NetProxy, [2]string{strconv.Itoa(me), strconv.Itoa(me) + ".000000"}); err != nil {
			t.Fatal(err)
		}
		f.out["limactl list --json"] = `{"name":"` + pidVM.String() + `","status":"Stopped","config":{}}`
		if in, err := l.inspect(t.Context(), pidVM); err != nil || backend.Status(in.Status) != statusBroken {
			t.Errorf("inspect: %+v, %v, want it Broken", in.Status, err)
		}
		var read string
		f.do = func(cl call) {
			if cl.line() == "limactl stop --force "+pidVM.String() {
				got, _ := pidFilesNow(l.Dirs.LimaVM(pidVM))
				read = got["ha.pid"]
				hostagent.Store(false)
			}
		}
		if err := l.Stop(t.Context(), pidVM); err != nil {
			t.Fatal(err)
		}
		if read != pidLine(me) {
			t.Errorf("ha.pid as Lima's forced stop read it: %q, calls %q", read, f.lines())
		}
		if in, err := l.inspect(t.Context(), pidVM); err != nil || backend.Status(in.Status) != backend.StatusStopped {
			t.Errorf("once it has gone: %+v, %v", in.Status, err)
		}
	})
}

// A pin the sandbox keeps from writing the files kills the hostagent
// devvm's start recorded by its pid and start, whatever its arguments say
// now, and says so once it has gone; when it couldn't end it, it says the
// VM may still run.
func TestContestedEndsTheRecordedHostagent(t *testing.T) {
	for _, ends := range []bool{true, false} {
		t.Run("ends "+strconv.FormatBool(ends), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l, f, hostagent := pidLima(t, "darwin")
				me := os.Getpid()
				if err := os.MkdirAll(l.Dirs.VM(pidVM).Run(), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := l.recordStart(pidVM, backend.NetProxy, [2]string{strconv.Itoa(me), strconv.Itoa(me) + ".000000"}); err != nil {
					t.Fatal(err)
				}
				l.ProcessArgs = func(int) ([]string, error) { return []string{"/bin/zsh"}, nil } // rewritten
				var sent []string
				l.Signal = func(pid int, sig syscall.Signal) error {
					sent = append(sent, strconv.Itoa(pid)+" "+sig.String())
					if ends {
						hostagent.Store(false)
					}
					return nil
				}
				ha := filepath.Join(l.Dirs.LimaVM(pidVM), "ha.pid")
				makeAt(t, ha, "full folder", "")
				t.Cleanup(func() { _ = os.RemoveAll(ha) })
				err := l.Stop(t.Context(), pidVM)
				want := "pid_files_contested"
				if !ends {
					want = "pid_files_contested_running"
				}
				if m, ok := errors.AsType[msg.M](err); !ok || m.ID() != want {
					t.Errorf("stop: %v, want %s", err, want)
				}
				if !slices.Equal(sent, []string{strconv.Itoa(me) + " killed"}) {
					t.Errorf("signals %q", sent)
				}
				if slices.ContainsFunc(f.lines(), func(s string) bool { return strings.HasPrefix(s, "limactl stop") }) {
					t.Error("Lima's stop ran")
				}
			})
		})
	}
}

// A second devvm's start that gets the pid lock once the first has started
// the VM on the hostagent it recorded runs no limactl start, which would
// start none, and keeps the record.
func TestSecondStartKeepsTheRecord(t *testing.T) {
	l, f, _ := pidLima(t, "darwin")
	me := strconv.Itoa(os.Getpid())
	if err := os.MkdirAll(l.Dirs.VM(pidVM).Run(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := l.recordStart(pidVM, backend.NetProxy, [2]string{me, me + ".000000"}); err != nil {
		t.Fatal(err)
	}
	cmd := l.limactl(t.Context(), "start", "--tty=false", pidVM.String())
	if ran, err := l.startPinned(t.Context(), pidVM, runOf(t, l, cmd), backend.NetProxy, time.Now()); ran != nil || err != nil {
		t.Fatal(ran, err)
	}
	if slices.Contains(f.lines(), "limactl start --tty=false "+pidVM.String()) {
		t.Error("limactl start ran")
	}
	if b, _ := os.ReadFile(l.Dirs.VM(pidVM).Started()); string(b) != me+" 1 "+me+".000000\n" {
		t.Errorf("the record: %q", b)
	}
}

// An open VM's limactl start on macOS runs under a profile that limits
// signals alone, so Lima's start signals nothing its pid files name.
func TestOpenStartSignalsNothing(t *testing.T) {
	l, _, _ := testLima(t, "darwin")
	wrap, _, err := l.confine("vm", backend.Confinement{Net: backend.NetDirect}, 0, false, sandboxFiles{})
	if err != nil || !slices.Equal(wrap, []string{seatbelt.Exec, "-p", signalsOnly}) {
		t.Errorf("wrap %q, %v", wrap, err)
	}
	if runtime.GOOS != "darwin" {
		return
	}
	victim := exec.CommandContext(t.Context(), "sleep", "30")
	if err := victim.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = victim.Process.Kill(); _ = victim.Wait() }()
	out, err := exec.CommandContext(t.Context(), seatbelt.Exec, "-p", signalsOnly, "kill", "-9", strconv.Itoa(victim.Process.Pid)).CombinedOutput() //nolint:gosec // the test's own sleep
	if err == nil {
		t.Errorf("the profile let kill signal another process: %s", out)
	}
	if err := victim.Process.Signal(syscall.Signal(0)); err != nil {
		t.Errorf("the victim: %v", err)
	}
}

// Before a start, with no hostagent of the VM's running, devvm takes off
// both pid files, Lima's own too, as Lima's start SIGKILLs what vz.pid
// names when ha.pid's process has gone.
func TestClearWithNoHostagent(t *testing.T) {
	l, _, hostagent := pidLima(t, "darwin")
	hostagent.Store(false)
	dir := l.Dirs.LimaVM(pidVM)
	writeAt(t, filepath.Join(dir, "ha.pid"), "999999999\n")
	writeAt(t, filepath.Join(dir, "vz.pid"), "1\n")
	if err := (vmPIDs{l, pidVM}).clear(); err != nil {
		t.Fatal(err)
	}
	for _, n := range pidNames() {
		if _, err := os.Lstat(filepath.Join(dir, n)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: %v", n, err)
		}
	}
}

// limactl delete -f removes the folder last, which fails on the pid files
// devvm locked: devvm takes them off and removes the empty folder, and a
// delete that fails with more left fails.
func TestDeletePinned(t *testing.T) {
	for _, c := range []struct {
		name    string
		left    bool
		wantErr bool
	}{{"the folder left empty", false, false}, {"more left", true, true}} {
		t.Run(c.name, func(t *testing.T) {
			l, f, hostagent := pidLima(t, "darwin")
			hostagent.Store(false)
			dir := l.Dirs.LimaVM(pidVM)
			writeAt(t, filepath.Join(dir, "lima.yaml"), "{}\n")
			writeAt(t, filepath.Join(dir, "ha.pid"), "1\n")
			f.do = func(cl call) {
				if cl.line() != "limactl delete -f "+pidVM.String() {
					return
				}
				// Lima removes all it can; the pinned files stay.
				_ = os.Remove(filepath.Join(dir, "lima.yaml"))
				if c.left {
					writeAt(t, filepath.Join(dir, "disk"), "")
				}
				for _, n := range pidNames() {
					if runtime.GOOS == "darwin" && os.Remove(filepath.Join(dir, n)) == nil {
						t.Errorf("%s wasn't locked", n)
					}
				}
			}
			f.fail = []string{"limactl delete -f"}
			err := (instanceLock{l, pidVM}).delete(t.Context())
			if (err != nil) != c.wantErr {
				t.Fatalf("delete: %v, want an error %v", err, c.wantErr)
			}
			if _, serr := os.Lstat(dir); errors.Is(serr, os.ErrNotExist) == c.wantErr {
				t.Errorf("the folder after: %v", serr)
			}
		})
	}
}
