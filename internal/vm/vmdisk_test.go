package vm

import (
	"context"
	"errors"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/backend/backendtest"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/project"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/vmname"
)

// kib is a disk of size KiB with free KiB free, its files unknown.
func kib(size, free uint64) diskSpace { return diskSpace{size: size << 10, free: free << 10} }

// The df lines the tests below print: df -P -k's header, and df -P -i's,
// as GNU's df writes them.
const (
	dfHead      = "Filesystem     1024-blocks    Used Available Capacity Mounted on\n"
	dfFilesHead = "Filesystem      Inodes  IUsed   IFree IUse% Mounted on\n"
)

// parseDiskSpace reads the one line of df -P -k that GNU's and
// BusyBox's df print for the VM's disk, counting from the right, so a
// device name with spaces still parses, then df -P -i's, when there is
// one. Anything else the VM could print (no line, two, a word for a
// number, a negative, a size past what any disk has, more free than the
// disk) reads as unknown; files that don't parse, such as btrfs's 0 and
// no percentage, leave only the files unknown.
func TestParseDiskSpace(t *testing.T) {
	const head = dfHead
	withFiles := func(files, free uint64) diskSpace {
		d := kib(100, 10)
		d.files, d.filesFree = files, free
		return d
	}
	line := head + "/dev/vda 100 90 10 90% /home\n"
	for name, tc := range map[string]struct {
		out  string
		want diskSpace
		ok   bool
	}{
		"gnu":            {head + "/dev/vda          4046848   38912   3782656       2% /home\n", kib(4046848, 3782656), true},
		"busybox":        {"Filesystem           1024-blocks    Used Available Capacity Mounted on\n/dev/root              4046848     38912   3782656   1% /\n", kib(4046848, 3782656), true},
		"no newline":     {head + "/dev/vda 100 90 10 90% /home", kib(100, 10), true},
		"newlines after": {line + "\n", kib(100, 10), true},
		"a full disk":    {head + "/dev/vda 4046848 4046848 0 100% /home\n", kib(4046848, 0), true},
		"spaces":         {head + "my disk 100 90 10 90% /home\n", kib(100, 10), true},
		"files":          {line + dfFilesHead + "/dev/vda 262144 262000 144 100% /home\n", withFiles(262144, 144), true},
		"busybox files":  {line + "Filesystem               Inodes      Used Available Capacity Mounted on\n/dev/root 262144 0 262144 0% /\n", withFiles(262144, 262144), true},
		"btrfs files":    {line + dfFilesHead + "/dev/vda 0 0 0 - /home\n", kib(100, 10), true},
		"files, a word":  {line + dfFilesHead + "/dev/vda many 0 0 0% /home\n", kib(100, 10), true},
		"more files":     {line + dfFilesHead + "/dev/vda 100 0 200 0% /home\n", kib(100, 10), true},
		"files, no head": {line + "/dev/vda 100 0 50 50% /home\n" + "/dev/vda 100 0 50 50% /home\n", kib(100, 10), true},
		"empty":          {"", diskSpace{}, false},
		"no data line":   {head, diskSpace{}, false},
		"two lines":      {line + "/dev/vdb 100 90 10 90% /x\n", diskSpace{}, false},
		"five lines":     {line + dfFilesHead + "/dev/vda 100 0 50 50% /home\n/dev/vdb 1 0 1 0% /x\n", diskSpace{}, false},
		"a word":         {head + "/dev/vda many 90 10 90% /home\n", diskSpace{}, false},
		"negative":       {head + "/dev/vda 100 90 -10 90% /home\n", diskSpace{}, false},
		"huge":           {head + "/dev/vda 99999999999999999999 90 10 90% /home\n", diskSpace{}, false},
		"past a PiB":     {head + "/dev/vda 2251799813685248 90 10 90% /home\n", diskSpace{}, false},
		"more free":      {head + "/dev/vda 100 0 200 0% /home\n", diskSpace{}, false},
		"a zero disk":    {head + "/dev/vda 0 0 0 0% /home\n", diskSpace{}, false},
		"too few":        {head + "100 90 10 /home\n", diskSpace{}, false},
		"another head":   {"Size Avail\n/dev/vda 100 90 10 90% /home\n", diskSpace{}, false},
		"translated":     {"Dateisystem 1K-Blöcke Benutzt Verfügbar Kapazität Eingehängt auf\n/dev/vda 100 90 10 90% /home\n", diskSpace{}, false},
		"plus sign":      {head + "/dev/vda +100 90 10 90% /home\n", diskSpace{}, false},
		"hex":            {head + "/dev/vda 0x10 90 10 90% /home\n", diskSpace{}, false},
		"blank lines":    {head + "\n/dev/vda 100 90 10 90% /home\n", diskSpace{}, false},
		"a stray CR":     {head + "/dev/vda 100 90 10\r 90% /home\n", diskSpace{}, false},
		"just a header":  {"Filesystem\n", diskSpace{}, false},
	} {
		got, ok := parseDiskSpace([]byte(tc.out))
		if ok != tc.ok || got != tc.want {
			t.Errorf("%s: %+v %v, want %+v %v", name, got, ok, tc.want, tc.ok)
		}
	}
}

// A disk is full with less than 1 MiB free, or room for fewer than 256
// files, and low with less than 512 MiB free or less than a tenth of it
// up to 2 GiB, or room for fewer files than a tenth of its own up to
// 65536. Files it didn't say count for neither.
func TestDiskSpaceFullAndLow(t *testing.T) {
	const gib = 1 << 30
	for _, tc := range []struct {
		d         diskSpace
		full, low bool
	}{
		{diskSpace{size: 4 * gib}, true, true},
		{diskSpace{size: 4 * gib, free: 1<<20 - 1}, true, true},
		{diskSpace{size: 4 * gib, free: 1 << 20}, false, true},
		{diskSpace{size: 4 * gib, free: 511 << 20}, false, true},
		{diskSpace{size: 4 * gib, free: 512 << 20}, false, false},
		{diskSpace{size: 20 * gib, free: 2*gib - 1}, false, true},
		{diskSpace{size: 20 * gib, free: 2 * gib}, false, false},
		{diskSpace{size: 100 * gib, free: 50 * gib}, false, false},
		{diskSpace{size: 200 * gib, free: 2*gib - 1}, false, true},
		{diskSpace{size: 200 * gib, free: 19 * gib}, false, false},
		{diskSpace{size: 200 * gib, free: 2 * gib}, false, false},
		{diskSpace{size: 4 * gib, free: 2 * gib, files: 262144, filesFree: 255}, true, true},
		{diskSpace{size: 4 * gib, free: 2 * gib, files: 262144, filesFree: 256}, false, true},
		{diskSpace{size: 4 * gib, free: 2 * gib, files: 262144, filesFree: 26213}, false, true},
		{diskSpace{size: 4 * gib, free: 2 * gib, files: 262144, filesFree: 26214}, false, false},
		{diskSpace{size: 200 * gib, free: 100 * gib, files: 13 << 20, filesFree: 1<<16 - 1}, false, true},
		{diskSpace{size: 200 * gib, free: 100 * gib, files: 13 << 20, filesFree: 1 << 16}, false, false},
		{diskSpace{size: 4 * gib, free: 2 * gib, files: 0, filesFree: 0}, false, false},
	} {
		if tc.d.full() != tc.full || (tc.d.spaceLow() || tc.d.filesLow()) != tc.low {
			t.Errorf("%+v: full %v low %v %v, want %v %v", tc.d, tc.d.full(), tc.d.spaceLow(), tc.d.filesLow(), tc.full, tc.low)
		}
	}
}

// The size to grow a disk to is about twice it, in whole GiB, and at
// least one more than it has.
func TestGrowTo(t *testing.T) {
	for disk, want := range map[float64]string{4: "8", 20: "40", 4.5: "9", 0.3: "2", 100: "200", 1.2: "3"} {
		if got := growTo(disk); got != want {
			t.Errorf("growTo(%v) = %s, want %s", disk, got, want)
		}
	}
}

// Space is written as messages show it: MB under a GiB, GiB with one
// decimal above.
func TestSpaceText(t *testing.T) {
	for n, want := range map[uint64]string{0: "0 MB", 300_000_000: "300 MB", 1 << 30: "1 GiB", 3 << 29: "1.5 GiB", 3_390_000_000: "3.2 GiB"} {
		if got := spaceText(n); got != want {
			t.Errorf("spaceText(%d) = %s, want %s", n, got, want)
		}
	}
}

// isDiskSpace reports whether argv is devvm's read of a VM's disk.
func isDiskSpace(argv []string) bool {
	return strings.Join(argv, " ") == strings.Join(diskSpaceArgv(), " ")
}

// devvm size reads a running VM's free space under a status line of its
// own, and shows none for a VM that doesn't say, or a stopped one, which
// it doesn't ask.
func TestShowSizeFree(t *testing.T) {
	e, f, _ := upEnv(t, allNative())
	st := existingVM(t, e, Options{Network: "open"})
	vm := st.Name()
	df := dfHead + "/dev/vda 4194304 1048576 3145728 25% /home\n"
	var label string
	f.ExecFunc = func(_ vmname.VM, argv []string, o backend.ExecOpts) error {
		if !isDiskSpace(argv) {
			return nil
		}
		m, _ := fake(e).Showing()
		label = m.ID()
		_, err := io.WriteString(o.Stdout, df)
		return err
	}
	got, err := (Settings{e}).ShowSize(t.Context(), false)
	if err != nil || !got.FreeKnown || got.Free != 3<<30 || label != "reading_vm_disk" {
		t.Errorf("running: %+v %v, under %q", got, err, label)
	}
	if text := got.Text(); !strings.HasSuffix(text, " free=3GiB\n") {
		t.Errorf("text %q", text)
	}
	df = "not df\n"
	if got, _ := (Settings{e}).ShowSize(t.Context(), false); got.FreeKnown {
		t.Errorf("one that doesn't say: %+v", got)
	}
	in := f.Instances[vm]
	in.Status = backend.StatusStopped
	f.Instances[vm] = in
	label = ""
	if got, _ := (Settings{e}).ShowSize(t.Context(), false); got.FreeKnown || label != "" {
		t.Errorf("stopped: %+v, asked under %q", got, label)
	}
}

// funcExec is a backend whose Exec is fn, with the call's context.
type funcExec struct {
	*backendtest.Fake
	fn func(ctx context.Context, argv []string, o backend.ExecOpts) error
}

func (f funcExec) Exec(ctx context.Context, _ vmname.VM, argv []string, o backend.ExecOpts) error {
	return f.fn(ctx, argv, o)
}

// readDiskSpace asks the VM with its own df, in the C locale, which it
// bounds: output past what devvm reads, a failed command, or one that
// doesn't finish in time reads as unknown, never as a size.
func TestReadDiskSpace(t *testing.T) {
	vm := vmname.VM("devvm-a-0123456789abcd")
	line := dfHead + "/dev/vda 100 90 10 90% /home\n"
	for name, tc := range map[string]struct {
		exec func(ctx context.Context, w io.Writer) error
		ok   bool
	}{
		"read":   {func(_ context.Context, w io.Writer) error { _, err := io.WriteString(w, line); return err }, true},
		"failed": {func(_ context.Context, w io.Writer) error { _, _ = io.WriteString(w, line); return io.ErrUnexpectedEOF }, false},
		"too much": {func(_ context.Context, w io.Writer) error {
			_, _ = io.WriteString(w, line+strings.Repeat("x", 4<<10))
			return nil
		}, false},
		"hangs":     {func(ctx context.Context, _ io.Writer) error { <-ctx.Done(); return ctx.Err() }, false},
		"hangs, ok": {func(ctx context.Context, w io.Writer) error { <-ctx.Done(); _, _ = io.WriteString(w, line); return nil }, false},
	} {
		var argv []string
		b := funcExec{Fake: backendtest.New("fake", nil), fn: func(ctx context.Context, a []string, o backend.ExecOpts) error {
			argv = a
			return tc.exec(ctx, o.Stdout)
		}}
		d, ok := readDiskSpace(t.Context(), b, vm, "", 50*time.Millisecond)
		if ok != tc.ok || ok && d != kib(100, 10) {
			t.Errorf("%s: %+v %v, want ok %v", name, d, ok, tc.ok)
		}
		if want := "env LC_ALL=C sh -c df -P -k /home && { df -P -i /home || true; }"; strings.Join(argv, " ") != want {
			t.Errorf("%s: ran %q", name, argv)
		}
	}
}

// diskVM is a fake backend whose VM vm prints df as its disk's space,
// with a disk of disk GiB, or none the backend can say for 0.
func diskVM(vm vmname.VM, df *string, disk float64) *backendtest.Fake {
	f := backendtest.New("fake", nil)
	f.Instances = map[vmname.VM]backend.Instance{}
	if disk > 0 {
		f.Instances[vm] = backend.Instance{Name: vm, Status: backend.StatusRunning, Size: backend.Size{DiskGiB: disk}}
	}
	f.ExecFunc = func(_ vmname.VM, argv []string, o backend.ExecOpts) error {
		if !isDiskSpace(argv) || *df == "" {
			return errors.New("no df")
		}
		_, err := io.WriteString(o.Stdout, *df)
		return err
	}
	return f
}

// A failure on a disk full of data, or of files, is named as such, with
// the disk's size as the backend has it; on a disk that isn't full, one
// that doesn't say, or one whose size the backend can't say, the
// failure stands as it was, never sized from the VM's own numbers.
func TestDiskFull(t *testing.T) {
	vm := vmname.VM("devvm-a-0123456789abcd")
	failed := errors.New("setup failed")
	full := dfHead + "/dev/vda 4046848 4046848 0 100% /home\n"
	noFiles := dfHead + "/dev/vda 4046848 0 2000000 0% /home\n" + dfFilesHead + "/dev/vda 262144 262144 0 100% /home\n"
	room := dfHead + "/dev/vda 4046848 0 2000000 0% /home\n"
	for name, tc := range map[string]struct {
		df   string
		disk float64
		want string
	}{
		"full":       {full, 4, "vm_disk_full disk=4 grow=8 vm=" + vm.String()},
		"no files":   {noFiles, 4, "vm_disk_files_full disk=4 grow=8 vm=" + vm.String()},
		"room":       {room, 4, ""},
		"no df":      {"", 4, ""},
		"no size":    {full, 0, ""},
		"bigger VM":  {full, 20, "vm_disk_full disk=20 grow=40 vm=" + vm.String()},
		"files, big": {noFiles, 20, "vm_disk_files_full disk=20 grow=40 vm=" + vm.String()},
	} {
		df := tc.df
		err := diskFull(t.Context(), diskVM(vm, &df, tc.disk), vm, "", failed)
		switch {
		case tc.want == "" && !errors.Is(err, failed):
			t.Errorf("%s: %v, want it as it was", name, err)
		case tc.want != "" && msg.NamesOf(err) != tc.want:
			t.Errorf("%s: %v, want %s", name, msg.NamesOf(err), tc.want)
		}
	}
}

// A slim VM whose own console said that a full disk stopped its boot fails
// its launch naming the disk, full of data or of files, with its size as
// the backend has it, and still as a VM that didn't boot; one whose size
// the backend can't say, or that stopped for another reason, keeps its
// error.
func TestBootDiskFull(t *testing.T) {
	vm := vmname.VM("devvm-a-0123456789abcd")
	stopped := backend.Logged(msg.SlimBootFailed("/console", vm))
	df := ""
	for name, tc := range map[string]struct {
		err  error
		disk float64
		want string
	}{
		"data":           {&backend.NoBootError{Err: stopped, DiskFull: true}, 4, "vm_disk_full disk=4 grow=8 vm=" + vm.String()},
		"files":          {&backend.NoBootError{Err: stopped, DiskFull: true, FilesFull: true}, 4, "vm_disk_files_full disk=4 grow=8 vm=" + vm.String()},
		"no size":        {&backend.NoBootError{Err: stopped, DiskFull: true}, 0, msg.NamesOf(stopped)},
		"another reason": {&backend.NoBootError{Err: stopped}, 4, msg.NamesOf(stopped)},
	} {
		err := bootDiskFull(t.Context(), diskVM(vm, &df, tc.disk), vm, tc.err)
		if got := msg.NamesOf(err); got != tc.want || !errors.Is(err, backend.ErrNoBoot) {
			t.Errorf("%s: %s, didn't boot %v, want %s", name, got, errors.Is(err, backend.ErrNoBoot), tc.want)
		}
	}
	if err := bootDiskFull(t.Context(), diskVM(vm, &df, 4), vm, nil); err != nil {
		t.Errorf("a start that worked: %v", err)
	}
}

// A launch whose VM a full disk stopped from booting names the disk, not
// the console log.
func TestLaunchBootDiskFull(t *testing.T) {
	t.Parallel()
	e, f, _, vm, _ := slimLaunched(t)
	stopVM(t, f, stateOf(t, e, vm))
	f.StartErr = func(vmname.VM, backend.Want) error {
		return &backend.NoBootError{Err: backend.Logged(msg.SlimBootFailed("/console", vm)), DiskFull: true, FilesFull: true}
	}
	if got, want := msg.NamesOf((Launch{e}).Up(t.Context(), slimOpts())), "vm_disk_files_full disk=20 grow=40 vm="+vm.String(); got != want {
		t.Errorf("%s, want %s", got, want)
	}
}

// A launch whose project folder has nowhere to be mounted, as its full
// disk had no room for the folder, names the disk.
func TestCheckMountedDiskFull(t *testing.T) {
	e, f, _ := upEnv(t, allNative())
	st := existingVM(t, e, Options{Network: "open"})
	if err := st.Update(t.Context(), func(st *state.VM) error { st.Layout = state.SlimLayout; return nil }); err != nil {
		t.Fatal(err)
	}
	vm := st.Name()
	in := f.Instances[vm]
	in.Size.DiskGiB = 4
	f.Instances[vm] = in
	f.ExecFunc = func(_ vmname.VM, argv []string, o backend.ExecOpts) error {
		switch {
		case isDiskSpace(argv):
			_, _ = io.WriteString(o.Stdout, dfHead+"/dev/vda 4046848 4046848 0 100% /home\n")
		case len(argv) == 3 && strings.HasPrefix(argv[2], "if mountpoint -q "):
			_, _ = io.WriteString(o.Stdout, "devvm-no-folder\n")
		}
		return nil
	}
	if got, want := msg.NamesOf((Launch{e}).Up(t.Context(), Options{})), "vm_disk_full disk=4 grow=8 vm="+vm.String(); got != want {
		t.Errorf("%s, want %s", got, want)
	}
}

// A launch warns of a disk low on space, or on files, naming what's
// free; it says nothing of one with room, one that doesn't say, or one
// whose size the backend can't say.
func TestWarnDiskLow(t *testing.T) {
	vm := vmname.VM("devvm-a-0123456789abcd")
	for name, tc := range map[string]struct {
		df   string
		disk float64
		want string
	}{
		"low":       {dfHead + "/dev/vda 4046848 4000000 292969 99% /home\n", 4, "vm_disk_low disk=4 free=300 MB grow=8 vm=" + vm.String()},
		"few files": {dfHead + "/dev/vda 4046848 0 2000000 0% /home\n" + dfFilesHead + "/dev/vda 262144 261144 1000 100% /home\n", 4, "vm_disk_files_low files=1000 grow=8 vm=" + vm.String()},
		"room":      {dfHead + "/dev/vda 4046848 0 2000000 0% /home\n", 4, ""},
		"no df":     {"", 4, ""},
		"no size":   {dfHead + "/dev/vda 4046848 4000000 292969 99% /home\n", 0, ""},
	} {
		var said []string
		r := &msg.Fake{OnWarn: func(m msg.M) { said = append(said, m.Names()) }}
		df := tc.df
		warnDiskLow(t.Context(), r, diskVM(vm, &df, tc.disk), vm, "")
		if got := strings.Join(said, "\n"); got != tc.want {
			t.Errorf("%s: said %q, want %q", name, got, tc.want)
		}
	}
}

// A --clone seed's room is what it writes: the objects its refs reach,
// the files it checks out, also ones that take far more than their
// objects, and each LFS object and changed file twice, for a linked
// worktree too, and nothing else in its repo's git folder, such as
// objects no ref reaches.
func TestSeedRoomWorktree(t *testing.T) {
	t.Parallel()
	top := t.TempDir()
	repo, wt := filepath.Join(top, "repo"), filepath.Join(top, "wt")
	gitIn(t, top, "init", "-q", "-b", "main", repo)
	gitIn(t, repo, "commit", "-q", "--allow-empty", "-m", "one")
	gitIn(t, repo, "worktree", "add", "-q", "-b", "feature", wt)
	// 3 MB that doesn't compress, in the repo's object store, first with
	// no ref to it.
	big := make([]byte, 3_000_000)
	_, _ = rand.NewChaCha8([32]byte{}).Read(big)
	if err := os.WriteFile(filepath.Join(wt, "big"), big, 0o600); err != nil {
		t.Fatal(err)
	}
	gitIn(t, wt, "hash-object", "-w", "big")
	seedOf := func() seedData {
		t.Helper()
		data := seedData{head: gitIn(t, wt, "rev-parse", "HEAD")}
		tree, err := newSeedTree(paths.Dirs{Temp: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(tree.close)
		if ok, err := tree.load(t.Context(), seedMirror(t, wt)); err != nil || !ok {
			t.Fatalf("its index: %v, %v", ok, err)
		}
		data.tree = tree
		return data
	}
	vm := vmname.VM("devvm-wt-0123456789abcd")
	small := dfHead + "/dev/vda 4046848 4044800 2048 100% /home\n"
	df := small
	tg := &target{b: diskVM(vm, &df, 4), f: project.Folder{Dir: wt, Name: vm}}
	data := seedOf()
	if err := seedRoom(t.Context(), tg, wt, data); err != nil {
		t.Errorf("an object no ref reaches counted: %v", msg.NamesOf(err))
	}
	data.lfs.objs = []lfsObject{{size: 2_000_000}}
	want := "clone_disk_small free=2 MB grow=8 need=4 MB vm=" + vm.String()
	if got := msg.NamesOf(seedRoom(t.Context(), tg, wt, data)); got != want {
		t.Errorf("an LFS object: %q, want %q", got, want)
	}
	gitIn(t, wt, "add", "big")
	gitIn(t, wt, "commit", "-q", "-m", "big")
	data = seedOf()
	want = "clone_disk_small free=2 MB grow=8 need=6 MB vm=" + vm.String()
	if got := msg.NamesOf(seedRoom(t.Context(), tg, wt, data)); got != want {
		t.Errorf("a 3 MB file: %q, want %q", got, want)
	}
	// Room for the files, but not for the pack too.
	df = dfHead + "/dev/vda 4046848 4042752 4096 99% /home\n"
	want = "clone_disk_small free=4 MB grow=8 need=6 MB vm=" + vm.String()
	if got := msg.NamesOf(seedRoom(t.Context(), tg, wt, data)); got != want {
		t.Errorf("room for its files alone: %q, want %q", got, want)
	}
	// With no index, as git clone --no-checkout leaves, its head's files
	// count.
	if got := msg.NamesOf(seedRoom(t.Context(), tg, wt, seedData{head: data.head})); got != want {
		t.Errorf("no index: %q, want %q", got, want)
	}
	// A git folder whose size can't be read is no bound on the pack.
	locked := filepath.Join(repo, ".git", "locked")
	if err := os.Mkdir(locked, 0); err != nil {
		t.Fatal(err)
	}
	if got := msg.NamesOf(seedRoom(t.Context(), tg, wt, data)); got != want {
		t.Errorf("a git folder it can't read: %q, want %q", got, want)
	}
	if err := os.Remove(locked); err != nil {
		t.Fatal(err)
	}
	// A VM that has an earlier try's pack can have the files too, so it
	// goes ahead with room for the pack alone, which git there writes
	// whole again, and is refused with less.
	begun := diskVM(vm, &df, 4)
	dfOf := begun.ExecFunc
	begun.ExecFunc = func(v vmname.VM, argv []string, o backend.ExecOpts) error {
		if strings.Contains(strings.Join(argv, " "), "/.git/devvm-seeded-refs\" ]") {
			return nil
		}
		return dfOf(v, argv, o)
	}
	again := &target{b: begun, f: tg.f}
	if err := seedRoom(t.Context(), again, wt, data); err != nil {
		t.Errorf("a try again: %v", msg.NamesOf(err))
	}
	df = small
	want = "clone_disk_small free=2 MB grow=8 need=3 MB vm=" + vm.String()
	if got := msg.NamesOf(seedRoom(t.Context(), again, wt, data)); got != want {
		t.Errorf("a try again with no room for the pack: %q, want %q", got, want)
	}
	// 30 MB of zeros, whose object is tiny, with room for the git folder
	// many times over; then changed, and so staged and put in place.
	if err := os.WriteFile(filepath.Join(wt, "big"), make([]byte, 30_000_000), 0o600); err != nil {
		t.Fatal(err)
	}
	df = dfHead + "/dev/vda 4046848 4026368 20480 99% /home\n"
	want = "clone_disk_small free=20 MB grow=8 need=63 MB vm=" + vm.String()
	if got := msg.NamesOf(seedRoom(t.Context(), tg, wt, seedOf())); got != want {
		t.Errorf("a changed file: %q, want %q", got, want)
	}
	gitIn(t, wt, "commit", "-q", "-a", "-m", "zeros")
	data = seedOf()
	want = "clone_disk_small free=20 MB grow=8 need=33 MB vm=" + vm.String()
	if got := msg.NamesOf(seedRoom(t.Context(), tg, wt, data)); got != want {
		t.Errorf("a file that compresses: %q, want %q", got, want)
	}
	// With room, a need git can't say, or a size the backend can't, it
	// goes ahead.
	df = dfHead + "/dev/vda 4046848 0 2000000 0% /home\n"
	if err := seedRoom(t.Context(), tg, wt, data); err != nil {
		t.Errorf("with room: %v", err)
	}
	df = small
	if err := seedRoom(t.Context(), tg, wt, seedData{head: strings.Repeat("1", 40)}); err != nil {
		t.Errorf("a need git can't say: %v", err)
	}
	tg.b = diskVM(vm, &df, 0)
	if err := seedRoom(t.Context(), tg, wt, data); err != nil {
		t.Errorf("no size: %v", err)
	}
}

// A --clone seed's pack counts at the size it's sent at, not what its
// objects take here: many loose versions of a file, which the pack holds
// as one and its changes, count once, and a commit whose file is packed
// here as a change to one that isn't sent counts the whole file.
func TestSeedRoomPack(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	gitIn(t, repo, "init", "-q", "-b", "main")
	gitIn(t, repo, "config", "gc.auto", "0")
	big := make([]byte, 1_000_000)
	_, _ = rand.NewChaCha8([32]byte{}).Read(big)
	for range 8 {
		big = append(big, "more\n"...)
		writeIn(t, repo, "big", string(big))
		gitIn(t, repo, "add", "big")
		gitIn(t, repo, "commit", "-q", "-m", "more")
	}
	vm := vmname.VM("devvm-a-0123456789abcd")
	df := dfHead + "/dev/vda 4046848 4043776 3072 99% /home\n"
	tg := &target{b: diskVM(vm, &df, 4), f: project.Folder{Dir: repo, Name: vm}}
	if err := seedRoom(t.Context(), tg, repo, seedData{head: gitIn(t, repo, "rev-parse", "HEAD")}); err != nil {
		t.Errorf("loose versions of a file: %v", msg.NamesOf(err))
	}
	gitIn(t, repo, "repack", "-adfq")
	df = dfHead + "/dev/vda 4046848 4045312 1536 100% /home\n"
	want := "clone_disk_small free=1 MB grow=8 need=2 MB vm=" + vm.String()
	if got := msg.NamesOf(seedRoom(t.Context(), tg, repo, seedData{head: gitIn(t, repo, "rev-parse", "HEAD~4")})); got != want {
		t.Errorf("a file packed as a change to one that isn't sent: %q, want %q", got, want)
	}
}

// A kernel move whose VM said its disk was full names the disk's size as
// the backend has it, and none when the backend can't say; a move between
// module sets of the kernel it's on says so, rather than name that kernel
// as the one it moves to.
func TestMoveDiskFullMsg(t *testing.T) {
	vm := vmname.VM("devvm-a-0123456789abcd")
	df := ""
	for _, c := range []struct {
		disk       float64
		sameKernel bool
		want       string
	}{
		{4, false, "kernel_move_disk_full disk=4 grow=8 version=7.0 vm=" + vm.String()},
		{0, false, "kernel_move_disk_full_unsized version=7.0 vm=" + vm.String()},
		{4, true, "kernel_modules_disk_full disk=4 grow=8 version=7.0 vm=" + vm.String()},
		{0, true, "kernel_modules_disk_full_unsized version=7.0 vm=" + vm.String()},
	} {
		if got := moveDiskFullMsg(t.Context(), diskVM(vm, &df, c.disk), vm, "7.0", c.sameKernel).Names(); got != c.want {
			t.Errorf("%v GiB, same kernel %v: %s, want %s", c.disk, c.sameKernel, got, c.want)
		}
	}
}

// A --clone seed whose disk had room before it started but whose copy
// failed on a disk then full says the disk is full (vm_disk_full), and a
// copy that fails on a disk with room keeps its own error.
func TestSeedDiskFull(t *testing.T) {
	t.Parallel()
	repo := filepath.Join(t.TempDir(), "repo")
	gitIn(t, filepath.Dir(repo), "init", "-q", "-b", "main", repo)
	gitIn(t, repo, "commit", "-q", "--allow-empty", "-m", "one")
	s, err := planSeed(t.Context(), ".", repo, nil)
	if err != nil {
		t.Fatal(err)
	}
	vm := vmname.VM("devvm-repo-0123456789abcd")
	room := dfHead + "/dev/vda 4046848 0 2000000 0% /home\n"
	full := dfHead + "/dev/vda 4046848 4046848 0 100% /home\n"
	for name, tc := range map[string]struct{ after, want string }{
		"full after": {full, "vm_disk_full disk=4 grow=8 vm=" + vm.String()},
		"room after": {room, "clone_seed_failed vm=" + vm.String()},
	} {
		df := room
		f := diskVM(vm, &df, 4)
		dfOf := f.ExecFunc
		sends := 0
		f.ExecFunc = func(v vmname.VM, argv []string, o backend.ExecOpts) error {
			if isDiskSpace(argv) {
				return dfOf(v, argv, o)
			}
			// The copy fails, as it would on a disk that filled up as it wrote.
			sends++
			_, _ = io.Copy(io.Discard, o.Stdin)
			df = tc.after
			return errors.New("no space left on device")
		}
		e := seeder{clones{&Env{Dirs: paths.Dirs{Temp: t.TempDir(), Data: t.TempDir()}, Reporter: &msg.Fake{}}}}
		tg := &target{b: f, f: project.Folder{Dir: repo, Name: vm}}
		err := e.seed(t.Context(), tg, s, msg.CopyingBranches())
		if got := msg.NamesOf(err); got != tc.want || sends != 1 {
			t.Errorf("%s: %s after %d sends, want %s", name, got, sends, tc.want)
		}
	}
}
