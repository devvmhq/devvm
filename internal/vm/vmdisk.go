package vm

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/gitprotect"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/platform"
	"github.com/devvmhq/devvm/internal/vmname"
)

// vmDiskDir is the folder devvm measures a VM's own disk at: on the slim
// layout /home is a bind of that disk, and on the legacy layout and a
// --from base it's on the root's file system, which is that disk.
const vmDiskDir = "/home"

// diskSpaceScript is what devvm runs in a VM, in the C locale
// (diskSpaceArgv), to read its own disk: df -P of vmDiskDir in KiB, then
// in files (inodes), which GNU's df and BusyBox's both take. A df without
// -i prints only the first.
const diskSpaceScript = "df -P -k " + vmDiskDir + " && { df -P -i " + vmDiskDir + " || true; }"

// diskSpaceArgv is diskSpaceScript's command line: in the C locale, as a
// translated header wouldn't parse.
func diskSpaceArgv() []string { return []string{"env", "LC_ALL=C", "sh", "-c", diskSpaceScript} }

// diskSpaceMax caps what of df's output devvm reads: two headers and a
// line each.
const diskSpaceMax = 1 << 10

// diskSpaceWait bounds reading it: root in the VM can make df hang.
const diskSpaceWait = 10 * time.Second

// diskSpaceMaxKiB is the largest disk devvm believes a VM reports, a PiB
// in KiB, and the most files: anything past it is a lie or a mistake.
const diskSpaceMaxKiB = 1 << 40

// diskSpace is a VM's own disk as its df reports it: its size and what's
// free to its user in bytes, which leaves out ext4's share for root, and
// the files (inodes) it has and has free, 0 files when it didn't say.
// The VM writes the numbers, so devvm only decides what to say by them.
type diskSpace struct{ size, free, files, filesFree uint64 }

// spaceFull reports whether the disk has less than 1 MiB free.
func (d diskSpace) spaceFull() bool { return d.free < 1<<20 }

// filesFull reports whether the disk, when it said, has room for fewer
// than 256 more files.
func (d diskSpace) filesFull() bool { return d.files > 0 && d.filesFree < 256 }

// full reports whether the disk is full of data or of files.
func (d diskSpace) full() bool { return d.spaceFull() || d.filesFull() }

// spaceLow reports whether the disk has less than 512 MiB free, or less
// than a tenth of it, up to 2 GiB.
func (d diskSpace) spaceLow() bool { return d.free < 512<<20 || d.free < min(d.size/10, 2<<30) }

// filesLow reports whether the disk, when it said, has room for fewer
// files than a tenth of its own, up to 65536.
func (d diskSpace) filesLow() bool { return d.files > 0 && d.filesFree < min(d.files/10, 1<<16) }

// readDiskSpace asks vm how much of its own disk is free, its connection
// carrying agent (diskSpaceArgv), giving up after wait. ok is false when
// it can't tell: the command failed, didn't end in time, or printed what
// parseDiskSpace refuses.
func readDiskSpace(ctx context.Context, b backend.Backend, vm vmname.VM, agent string, wait time.Duration) (d diskSpace, ok bool) {
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	out := &bounded{max: diskSpaceMax}
	err := b.Exec(ctx, vm, diskSpaceArgv(), backend.ExecOpts{Stdout: out, Stderr: io.Discard, Agent: agent})
	if err != nil || ctx.Err() != nil || out.over {
		return diskSpace{}, false
	}
	return parseDiskSpace(out.Bytes())
}

// dfLine is a line of df -P after its header, counted from the right, as
// a device's name may hold spaces: the size, used and available, in KiB
// or files, the capacity and the folder it's mounted on.
var dfLine = regexp.MustCompile(`^\S.* ([0-9]+) +([0-9]+) +([0-9]+) +[0-9]+% +/\S*$`)

// parseDiskSpace reads diskSpaceArgv's output: df -P -k's, a header that
// starts with Filesystem, then exactly one line, its numbers whole KiB,
// and then df -P -i's, the same in files, or nothing, with any line
// breaks after them. Anything else, a size of 0 or past diskSpaceMaxKiB,
// or more free than the disk has, is refused. Files that don't parse
// leave the files unknown, as a file system without a count of its own,
// such as btrfs, reports 0 and no percentage.
func parseDiskSpace(out []byte) (diskSpace, bool) {
	lines := bytes.Split(bytes.TrimRight(out, "\n"), []byte("\n"))
	if len(lines) != 2 && len(lines) != 4 {
		return diskSpace{}, false
	}
	size, free, ok := parseDfPair(lines[0], lines[1])
	if !ok {
		return diskSpace{}, false
	}
	d := diskSpace{size: size << 10, free: free << 10}
	if len(lines) == 4 {
		if files, filesFree, ok := parseDfPair(lines[2], lines[3]); ok {
			d.files, d.filesFree = files, filesFree
		}
	}
	return d, true
}

// parseDfPair reads a df -P header and its one line: the size and what's
// available, refused as parseDiskSpace says.
func parseDfPair(head, line []byte) (size, free uint64, ok bool) {
	if !bytes.HasPrefix(head, []byte("Filesystem ")) {
		return 0, 0, false
	}
	m := dfLine.FindSubmatch(line)
	if m == nil {
		return 0, 0, false
	}
	size, err1 := strconv.ParseUint(string(m[1]), 10, 64)
	free, err2 := strconv.ParseUint(string(m[3]), 10, 64)
	if err1 != nil || err2 != nil || size == 0 || size > diskSpaceMaxKiB || free > size {
		return 0, 0, false
	}
	return size, free, true
}

// growGiB is the size in whole GiB to grow a disk of disk GiB to, which
// devvm suggests: twice it, rounded up, and at least 1 GiB more.
func growGiB(disk float64) float64 { return max(math.Ceil(disk*2), math.Ceil(disk)+1) }

// growTo is growGiB as messages give it.
func growTo(disk float64) string { return gibNumber(growGiB(disk)) }

// gibNumber is a number of GiB as messages give it: 4, 4.5.
func gibNumber(g float64) string { return strconv.FormatFloat(g, 'f', -1, 64) }

// spaceText is n bytes as messages show free space: whole MB of a
// million bytes under a GiB, else GiB with at most one decimal.
func spaceText(n uint64) string {
	if n < 1<<30 {
		return strconv.FormatUint(n/1_000_000, 10) + " MB"
	}
	return strconv.FormatFloat(math.Round(float64(n)/(1<<30)*10)/10, 'f', -1, 64) + " GiB"
}

// diskGiB is vm's disk in GiB as b has it, what the messages name and
// grow from; ok is false when b can't say, and then devvm says nothing
// of the disk, as it never takes the VM's own numbers for its size.
func diskGiB(ctx context.Context, b backend.Backend, vm vmname.VM) (float64, bool) {
	in, err := b.Inspect(ctx, vm)
	if err != nil || in.Size.DiskGiB <= 0 {
		return 0, false
	}
	return in.Size.DiskGiB, true
}

// fullMsg is vm_disk_full for a disk of disk GiB full of data, or
// vm_disk_files_full for one full of files.
func fullMsg(files bool, disk float64, vm vmname.VM) msg.M {
	if files {
		return msg.VMDiskFilesFull(gibNumber(disk), growTo(disk), vm)
	}
	return msg.VMDiskFull(gibNumber(disk), growTo(disk), vm)
}

// bootDiskFull is err, a start's of vm, told as vm_disk_full or
// vm_disk_files_full when the VM didn't boot and wrote that its disk was
// full (backend.NoBootError.DiskFull), still a NoBootError; else err as
// it is, and so when the backend can't say the disk's size.
func bootDiskFull(ctx context.Context, b backend.Backend, vm vmname.VM, err error) error {
	nb, ok := errors.AsType[*backend.NoBootError](err)
	if !ok || !nb.DiskFull {
		return err
	}
	disk, ok := diskGiB(ctx, b, vm)
	if !ok {
		return err
	}
	return &backend.NoBootError{Err: backend.Logged(fullMsg(nb.FilesFull, disk, vm)), DiskFull: true, FilesFull: nb.FilesFull}
}

// moveDiskFullMsg is kernel_move_disk_full for vm, whose disk had no room
// for kernel version's modules folder, as its own console said, or
// kernel_modules_disk_full when sameKernel, a move to the other set of
// the kernel it's on, whose folder is the set's own: the disk's size and
// the size to grow it to are b's, and without them it's the _unsized
// one, as devvm never takes the VM's own numbers for its size.
func moveDiskFullMsg(ctx context.Context, b backend.Backend, vm vmname.VM, version string, sameKernel bool) msg.M {
	disk, ok := diskGiB(ctx, b, vm)
	switch {
	case sameKernel && !ok:
		return msg.KernelModulesDiskFullUnsized(version, vm)
	case sameKernel:
		return msg.KernelModulesDiskFull(gibNumber(disk), growTo(disk), version, vm)
	case !ok:
		return msg.KernelMoveDiskFullUnsized(version, vm)
	}
	return msg.KernelMoveDiskFull(gibNumber(disk), growTo(disk), version, vm)
}

// diskFull is a failure in vm told as what it likely was: logged, as
// vm_disk_full or vm_disk_files_full, when vm's own disk is full, read
// once the failure happened, its connection carrying agent; else failed
// as it is, and so when the backend can't say the disk's size.
func diskFull(ctx context.Context, b backend.Backend, vm vmname.VM, agent string, failed error) error {
	d, ok := readDiskSpace(ctx, b, vm, agent, diskSpaceWait)
	if !ok || !d.full() {
		return failed
	}
	disk, ok := diskGiB(ctx, b, vm)
	if !ok {
		return failed
	}
	return backend.Logged(fullMsg(!d.spaceFull(), disk, vm))
}

// seedRoom refuses a --clone seed of data, the repo's at dir, into t's VM
// that its own disk has no room for (clone_disk_small): its pack
// (packSize) and its files (seedFiles). The pack is at most the repo's git
// folder here, its common dir as readSeed reads it (a linked worktree's is
// its repo's), so a disk with room for that and the files goes ahead
// without making the pack twice. In a VM that has an earlier try's pack
// (seedBegun), only the pack counts. A VM that doesn't say what it has
// free, or whose size the backend can't say, or a repo whose sizes git
// can't say, is let through; a full disk then fails the seed as
// vm_disk_full, as one full before it starts is.
func seedRoom(ctx context.Context, t *target, dir string, data seedData) error {
	_, common, err := gitprotect.OwnRepo(dir)
	if err != nil {
		return msg.CloneSeedFailed(t.f.Name).Because(err)
	}
	d, ok := readDiskSpace(ctx, t.b, t.f.Name, t.agent, diskSpaceWait)
	if !ok {
		return nil
	}
	disk, ok := diskGiB(ctx, t.b, t.f.Name)
	switch {
	case !ok:
		return nil
	case d.full():
		return fullMsg(!d.spaceFull(), disk, t.f.Name)
	}
	files, ok := seedFiles(ctx, dir, data)
	if !ok {
		return nil
	}
	// A folder it can't read whole, as while git gc runs, is no bound.
	if most, err := platform.DiskUsage(common); err == nil && d.free >= files+uint64(max(most, 0)) {
		return nil
	}
	need, ok := packSize(ctx, dir, data)
	if !ok {
		return nil
	}
	if !seedBegun(ctx, t, dir) {
		need += files
	}
	if d.free >= need {
		return nil
	}
	grow := max(growGiB(disk), math.Ceil(disk+float64(need-d.free)/(1<<30)+1))
	return msg.CloneDiskSmall(spaceText(d.free), gibNumber(grow), spaceText(need), t.f.Name)
}

// seedBegun reports whether an earlier try of the seed into the clone at
// dir in t's VM, whose repo isn't marked done (initRepos), was cut short
// once its pack was in (seedApply's devvm-seeded-refs). The VM's disk can
// then have files that this try won't write again, so what's free is held
// only against the pack, which git there writes whole before it finds it
// has it. What a try cut short before then left is gone (initRepos). The
// VM answers, which only chooses between a refusal and a copy that its
// full disk fails.
func seedBegun(ctx context.Context, t *target, dir string) bool {
	ctx, cancel := context.WithTimeout(ctx, diskSpaceWait)
	defer cancel()
	return t.exec(ctx, []string{"sh", "-c", `[ -f "$1/.git/devvm-seeded-refs" ]`, "sh", dir},
		backend.ExecOpts{Stdout: io.Discard, Stderr: io.Discard}) == nil
}

// seedFiles is about the bytes of the files that the seed of data, the
// repo's at dir, writes to the VM's disk beside its pack: those of the
// working tree (seedTree.size), or of the head a repo with no index is
// checked out at, and each LFS object twice, the object and the file it's
// checked out as. ok is false when git here can't say.
func seedFiles(ctx context.Context, dir string, data seedData) (n uint64, ok bool) {
	for _, o := range data.lfs.objs {
		n += uint64(max(o.size, 0)) * 2
	}
	if data.tree == nil {
		// Each line is a file's mode, type, object and size, then its path.
		out, err := gitOut(ctx, seedGit(ctx, dir), "ls-tree", "-r", "-l", data.head)
		for line := range strings.Lines(out) {
			if f := strings.Fields(line); len(f) > 3 {
				if size, err := strconv.ParseUint(f[3], 10, 64); err == nil {
					n += size
				}
			}
		}
		return n, err == nil
	}
	files, err := data.tree.size(ctx)
	return n + files, err == nil
}

// packSize is the bytes of the pack of data, the repo's at dir, which it
// makes as the seed does (packCmd) and counts, keeping none of it. What
// the objects take here (git rev-list --disk-usage) says neither the most
// nor the least of it: each version of a file that isn't packed yet takes
// its whole size here, and one packed as a change to an object that isn't
// sent takes only the change. ok is false when git here can't make the
// pack, whose errors the seed then logs as it fails the same way.
func packSize(ctx context.Context, dir string, data seedData) (n uint64, ok bool) {
	cmd, list, err := packCmd(ctx, dir, data, io.Discard, io.Discard)
	if err != nil {
		return 0, false
	}
	pack, err := startPack(cmd, list)
	if err != nil {
		return 0, false
	}
	size, err := io.Copy(io.Discard, pack)
	packErr, listErr := pack.finish()
	return uint64(max(size, 0)), err == nil && packErr == nil && listErr == nil
}

// warnDiskLow warns through r when vm's own disk is low on space
// (vm_disk_low) or on files (vm_disk_files_low), its connection carrying
// agent; it says nothing when there's room, or devvm can't tell or can't
// say the disk's size.
func warnDiskLow(ctx context.Context, r msg.Reporter, b backend.Backend, vm vmname.VM, agent string) {
	d, ok := readDiskSpace(ctx, b, vm, agent, diskSpaceWait)
	if !ok || !d.spaceLow() && !d.filesLow() {
		return
	}
	disk, ok := diskGiB(ctx, b, vm)
	switch {
	case !ok:
	case d.spaceLow():
		r.Warn(msg.VMDiskLow(gibNumber(disk), spaceText(d.free), growTo(disk), vm))
	default:
		r.Warn(msg.VMDiskFilesLow(strconv.FormatUint(d.filesFree, 10), growTo(disk), vm))
	}
}
