package platform

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/devvmhq/devvm/internal/leaktest"
	"github.com/devvmhq/devvm/internal/skiptest"
)

// memMounts are mounts whose binds are kept in memory, by each file's
// device, inode and birth time, so what pins and keeps them runs where
// nothing can bind (a host that gives devvm no namespace, as CI's runner):
// a file it bound is a mount's root, read-only as it was bound, until a
// file renamed over it, a file of its own, takes its name. The birth time
// tells a new file from one that was removed, whose inode ext4 gives the
// next file it makes.
type memMounts struct {
	mu      sync.Mutex
	binds   map[[4]uint64]bool // read-only, by device, inode and birth time
	private error              // what private returns
	moved   int                // how many binds to come find their target moved away
	none    bool               // binds bind nothing
}

func newMemMounts() *memMounts { return &memMounts{binds: map[[4]uint64]bool{}} }

// inode is f's device, inode and birth time.
func inode(f *os.File) ([4]uint64, error) {
	var sx unix.Statx_t
	if err := unix.Statx(int(f.Fd()), "", unix.AT_EMPTY_PATH, unix.STATX_INO|unix.STATX_BTIME, &sx); err != nil {
		return [4]uint64{}, err
	}
	if sx.Mask&unix.STATX_BTIME == 0 {
		return [4]uint64{}, errors.New("this file system keeps no birth times, which tell a new file from a removed one of the same inode")
	}
	return [4]uint64{unix.Mkdev(sx.Dev_major, sx.Dev_minor), sx.Ino, uint64(sx.Btime.Sec), uint64(sx.Btime.Nsec)}, nil //nolint:gosec // a birth time is after 1970
}

// birthTimes skips t when the file system of dir keeps no birth times,
// which memMounts needs.
func birthTimes(t *testing.T, dir string) {
	t.Helper()
	f, err := os.Open(dir) //nolint:gosec // the test's own folder
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if _, err := inode(f); err != nil {
		skiptest.Skip(t, skiptest.FSLacks("birth-times"), "the mounts in memory tell files apart by their birth times")
	}
}

func (m *memMounts) mounts() mounts {
	return mounts{
		private: func() error { return m.private },
		bind: func(target *os.File, _ string, readOnly bool) error {
			m.mu.Lock()
			defer m.mu.Unlock()
			if m.moved > 0 {
				m.moved--
				return errMovedAway
			}
			k, err := inode(target)
			if err == nil && !m.none {
				m.binds[k] = readOnly
			}
			return err
		},
		bound: func(f *os.File) (root, readOnly bool) {
			m.mu.Lock()
			defer m.mu.Unlock()
			k, err := inode(f)
			readOnly, root = m.binds[k]
			return err == nil && root, readOnly
		},
	}
}

// What pins and checks them, with binds in memory: PinAll stops at a
// namespace whose mounts can't be made private, at a path it can't pin,
// and at a bind that leaves its path unpinned; a bind whose target a rename
// took away is tried again, up to its tries; a pin is read-only only as it
// was bound, and only while its file has no other name; and the probe
// refuses a pin it can still write.
func TestPinsInMemory(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	birthTimes(t, dir)
	f := filepath.Join(dir, "f")
	if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "fifo"), 0o600); err != nil {
		t.Fatal(err)
	}
	ro := []Pin{{Path: "f", ReadOnly: true}}
	m := newMemMounts()
	m.private = errors.New("no private mounts")
	if err := m.mounts().pinAll(dir, ro); !errors.Is(err, m.private) {
		t.Errorf("mounts that can't be private: %v", err)
	}
	m.private = nil
	if err := m.mounts().pinAll(filepath.Join(dir, "gone"), ro); err == nil {
		t.Error("pinned beneath a folder that isn't there")
	}
	if err := m.mounts().pinAll(dir, []Pin{{Path: "fifo", ReadOnly: true}}); err == nil {
		t.Error("pinned a FIFO")
	}
	m.none = true
	if err := m.mounts().pinAll(dir, ro); err == nil || !strings.Contains(err.Error(), "not pinned once bound") {
		t.Errorf("a bind that binds nothing: %v", err)
	}
	m.none = false
	root, err := OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	m.moved = pinTries
	if err := m.mounts().pinBeneath(root, "f", true); !errors.Is(err, errMovedAway) {
		t.Errorf("moved away at every try: %v", err)
	}
	m.moved = pinTries - 1
	if err := m.mounts().pinBeneath(root, "f", false); err != nil || !m.mounts().pinned(root, "f", false) || m.mounts().pinned(root, "f", true) {
		t.Errorf("pinned writable at its last try: %v", err)
	}
	if err := m.mounts().pinAll(dir, ro); err != nil || !m.mounts().pinned(root, "f", true) {
		t.Errorf("pinned read-only: %v", err)
	}
	if err := os.Link(f, filepath.Join(dir, "g")); err != nil {
		t.Fatal(err)
	}
	if m.mounts().pinned(root, "f", true) || !errors.Is(m.mounts().pinBeneath(root, "f", true), ErrLinked) {
		t.Error("pinned read-only with another name")
	}
	if err := os.Remove(filepath.Join(dir, "g")); err != nil {
		t.Fatal(err)
	}
	if err := m.mounts().probePin(dir); err == nil || !strings.Contains(err.Error(), "writable") {
		t.Errorf("the probe of a pin it can write: %v", err)
	}
}

// RunPinned, with binds in memory: it pins before its child runs, pins
// again a file renamed over its pin, tells once of a pin that's gone and
// of one with another name, and returns once its child ends. A pin it
// can't make never lets its child run.
func TestRunPinnedInMemory(t *testing.T) {
	leaktest.Check(t)
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	birthTimes(t, dir)
	f, ran, end := filepath.Join(dir, "f"), filepath.Join(dir, "ran"), filepath.Join(dir, "end")
	if err := os.WriteFile(f, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The child says it runs, then waits for the test to end it.
	child := []string{"/bin/sh", "-c", `: > "$0"; while [ ! -e "$1" ]; do sleep 0.01; done`, ran, end}
	m := newMemMounts()
	m.private = errors.New("no private mounts")
	if err := m.mounts().runPinned(dir, []Pin{{Path: "f", ReadOnly: true}}, child, time.Hour, nil); !errors.Is(err, m.private) {
		t.Errorf("a pin it can't make: %v", err)
	}
	if _, err := os.Stat(ran); err == nil {
		t.Fatal("its child ran unpinned")
	}
	m.private = nil
	reports := make(chan string, 8)
	done, finished := make(chan error, 1), make(chan struct{})
	go func() {
		defer close(finished)
		done <- m.mounts().runPinned(dir, []Pin{{Path: "f", ReadOnly: true}}, child, 10*time.Millisecond, func(path, what string) {
			reports <- path + " " + what
		})
	}()
	// A test that fails part way still ends the child, and so the keeper, before the leak check.
	t.Cleanup(func() {
		_ = os.WriteFile(end, nil, 0o600)
		<-finished
	})
	// What the test waits for, or the keeper's end, which is too early.
	await := func(what string, ok func() bool) {
		t.Helper()
		for range 1000 {
			if ok() {
				return
			}
			select {
			case err := <-done:
				t.Fatalf("it ended before %s: %v", what, err)
			case <-time.After(10 * time.Millisecond):
			}
		}
		t.Fatalf("no sign of %s", what)
	}
	await("its child ran", func() bool { _, err := os.Stat(ran); return err == nil })
	root, err := OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	if !m.mounts().pinned(root, "f", true) {
		t.Error("its child ran before f was pinned")
	}
	replace := func() {
		t.Helper()
		if err := os.WriteFile(f+".new", []byte("new"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(f+".new", f); err != nil {
			t.Fatal(err)
		}
	}
	for _, step := range []struct {
		do   func()
		want string
	}{
		{replace, PinAgain},
		{func() { must(t, os.Remove(f)) }, PinLost},
		{replace, PinAgain},
		{func() { must(t, os.Link(f, filepath.Join(dir, "g"))) }, PinLinked},
	} {
		step.do()
		var got string
		await("f "+step.want, func() bool {
			select {
			case got = <-reports:
				return true
			default:
				return false
			}
		})
		if got != "f "+step.want {
			t.Fatalf("told %q, want f %s", got, step.want)
		}
	}
	if err := os.WriteFile(end, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("its child's end: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("it went on after its child ended")
	}
	select {
	case got := <-reports:
		t.Errorf("told again: %q", got)
	default:
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// Why the kernel refuses an unprivileged user namespace, from its
// settings: AppArmor's first, then the clone switch, then the count.
func TestUsernsLimit(t *testing.T) {
	for want, settings := range map[string]map[string]string{
		"apparmor": {"/proc/sys/kernel/apparmor_restrict_unprivileged_userns": "1", "/proc/sys/kernel/unprivileged_userns_clone": "0"},
		"sysctl":   {"/proc/sys/kernel/apparmor_restrict_unprivileged_userns": "0", "/proc/sys/kernel/unprivileged_userns_clone": "0"},
		"max":      {"/proc/sys/user/max_user_namespaces": "0"},
		"":         {"/proc/sys/kernel/unprivileged_userns_clone": "1", "/proc/sys/user/max_user_namespaces": "63768"},
	} {
		if got := usernsLimit(func(p string) string { return settings[p] }); got != want {
			t.Errorf("%v: %q, want %q", settings, got, want)
		}
	}
}

// A mount's root is pinned in place; read-only only on a read-only mount.
func TestPinnedMountRoot(t *testing.T) {
	root, err := OpenRoot("/")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	if !Pinned(root, "proc", false) || Pinned(root, "proc", true) {
		t.Error("/proc: not a writable mount's root")
	}
}

// keep, where it can't pin (no namespace here): a pin it can't make
// again is told once, a file with another name as linked, until the child
// ends, whose end it returns. A folder holding a hook with another name
// is linked too.
func TestKeep(t *testing.T) {
	if os.Geteuid() == 0 {
		skiptest.Skip(t, skiptest.Root(), "it needs a mount to fail, and root's would be this host's")
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "hooks"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"f", "hooks/pre-commit"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Link(filepath.Join(dir, "hooks/pre-commit"), filepath.Join(dir, "other")); err != nil {
		t.Fatal(err)
	}
	root, err := OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	if err := PinBeneath(root, "hooks", true); !errors.Is(err, ErrLinked) {
		t.Errorf("a hooks folder with a linked hook: %v", err)
	}
	if Pinned(root, "hooks", true) {
		t.Error("pinned")
	}
	changed := make(chan struct{}, 1)
	done := make(chan error, 1)
	var reports []string
	end := errors.New("child ended")
	go func() {
		changed <- struct{}{}
		time.Sleep(150 * time.Millisecond)
		done <- end
	}()
	err = kernelMounts().keep(root, []Pin{{Path: "f", ReadOnly: true}, {Path: "hooks", ReadOnly: true}}, changed, done, 20*time.Millisecond, func(path, what string) {
		reports = append(reports, path+" "+what)
	})
	if !errors.Is(err, end) || !slices.Equal(reports, []string{"f " + PinLost, "hooks " + PinLinked}) {
		t.Errorf("keep: %v, reports %q", err, reports)
	}
	if got := pinFolders("/p", []Pin{{Path: ".git", ReadOnly: false}, {Path: ".git/config", ReadOnly: true}}); !slices.Equal(got, []string{"/p", "/p/.git"}) {
		t.Errorf("folders %q", got)
	}
}

// Linux has neither the user-immutable flag nor a keychain: their calls
// say so, and do nothing.
func TestLinuxHasNone(t *testing.T) {
	ctx := t.Context()
	if HasImmutableFlag || Chflags(ctx, "uchg", "/x") == nil || Immutable("/x") || HasKeychain {
		t.Error("an immutable flag on Linux")
	}
	if _, err := KeychainGet(ctx, "s", "a"); err == nil || KeychainSet(ctx, "s", "a", "l", "v") == nil || KeychainDelete(ctx, "s", "a") == nil {
		t.Error("a keychain on Linux")
	}
	if ExcludeFromBackup(ctx, "/x") != nil {
		t.Error("a backup to exclude from")
	}
}

// The probe's last check: a file it can write isn't pinned, nor one it
// can't for want of permission; only a read-only file system's refusal
// passes.
func TestReadOnlyFS(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "f")
	if err := os.WriteFile(f, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if readOnlyFS(f) == nil {
		t.Error("a writable file passed")
	}
	if os.Getuid() != 0 {
		if err := os.Chmod(f, 0o400); err != nil {
			t.Fatal(err)
		}
		if err := readOnlyFS(f); err == nil || errors.Is(err, os.ErrNotExist) {
			t.Errorf("a file without write permission: %v", err)
		}
	}
	if readOnlyFS(filepath.Join(dir, "gone")) == nil {
		t.Error("a file that isn't there passed")
	}
}

// runChild runs a child to its end and returns its exit; one that can't
// start is an error. Nothing of it runs on once it returns: the goroutine
// that passes the child signals ends with it.
func TestRunChild(t *testing.T) {
	leaktest.Check(t)
	if err := runChild(exec.Command("/bin/true")); err != nil { //nolint:noctx // ends on its own
		t.Errorf("true: %v", err)
	}
	var exit *exec.ExitError
	if err := runChild(exec.Command("/bin/false")); !errors.As(err, &exit) { //nolint:noctx // ends on its own
		t.Errorf("false: %v", err)
	}
	if err := runChild(exec.Command("/no/such/program")); err == nil { //nolint:noctx // never runs
		t.Error("ran what isn't there")
	}
	// A watch that can't be made refuses RunPinned before anything is
	// pinned or run: here, a folder that isn't there to open.
	if err := RunPinned("/no/such/folder", []Pin{{Path: "f", ReadOnly: true}}, []string{"/bin/true"}, time.Second, nil); err == nil {
		t.Error("ran pinned beneath a folder that isn't there")
	}
}

// ExecUnprivileged drops what it can keep and fails like exec when the
// program isn't there (in a child: it sets no-new-privileges for good).
func TestExecUnprivileged(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.CommandContext(t.Context(), self, "pin-helper", "unprivileged").CombinedOutput() //nolint:gosec // the test binary itself
	if err == nil {
		t.Errorf("ran what isn't there: %s", out)
	}
}
