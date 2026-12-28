package lima

import (
	"archive/tar"
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"testing/fstest"

	"github.com/devvmhq/devvm/assets"
	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/exectest"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/platform"
	"github.com/devvmhq/devvm/internal/skiptest"
)

// writeTar writes a tarball of the files, name and contents, in order.
func writeTar(t *testing.T, path string, files ...[2]string) {
	t.Helper()
	fh, err := os.Create(path) //nolint:gosec // the test's own folder
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(fh)
	for _, f := range files {
		if err := tw.WriteHeader(&tar.Header{Name: f[0], Mode: 0o600, Size: int64(len(f[1]))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(f[1])); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := fh.Close(); err != nil {
		t.Fatal(err)
	}
}

// Docker's own image store names the config, containerd's the manifest;
// what isn't a regular file at the export's name is no export.
func TestExportIs(t *testing.T) {
	dir := t.TempDir()
	h, m := strings.Repeat("a", 64), strings.Repeat("b", 64)
	both := filepath.Join(dir, "i.tar")
	writeTar(t, both, [2]string{"blobs/sha256/" + h, "{}"}, [2]string{"manifest.json", `[{"Config":"blobs/sha256/` + h + `"}]`},
		[2]string{"index.json", `{"manifests":[{"digest":"sha256:` + m + `"}]}`})
	old := filepath.Join(dir, "old.tar")
	writeTar(t, old, [2]string{"manifest.json", `[{"Config":"` + h + `.json"}]`})
	// Neither is an export docker save writes: a FIFO would hold the read,
	// and a link leads elsewhere.
	fifo, link := filepath.Join(dir, "fifo.tar"), filepath.Join(dir, "link.tar")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(both, link); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		file, id string
		want     bool
	}{
		{both, "sha256:" + h, true},
		{both, "sha256:" + m, true},
		{both, "sha256:" + strings.Repeat("c", 64), false},
		{both, "sha256:x", false},
		{both, h, false},
		{old, "sha256:" + h, true},
		{old, "sha256:" + m, false},
		{filepath.Join(dir, "none.tar"), "sha256:" + h, false},
		{fifo, "sha256:" + h, false},
		{link, "sha256:" + h, false},
	} {
		if got := exportIs(c.file, c.id); got != c.want {
			t.Errorf("exportIs(%s, %s) = %v", filepath.Base(c.file), c.id, got)
		}
	}
}

// A conversion works in a folder of its own in devvm's folder for
// temporary work, which goes however it ends, and no command it runs, such
// as limactl start, whose hostagent outlives it, gets a TMPDIR of devvm's.
func TestConvertFolder(t *testing.T) {
	users := t.TempDir()
	t.Setenv("TMPDIR", users)
	v := newConverting(t)
	l, f := v.l, v.f
	f.fail = []string{"limactl shell"}
	if _, err := v.convert(t.Context()); msg.IDOf(err) == "" {
		t.Fatalf("convert: %v, want its script's failure", err)
	}
	var started, ran bool
	for _, c := range f.calls {
		for _, kv := range c.env {
			if v, ok := strings.CutPrefix(kv, "TMPDIR="); ok && v != users {
				t.Errorf("%s gets TMPDIR=%s", c.line(), v)
			}
		}
		started = started || strings.HasPrefix(c.line(), "limactl start")
		ran = ran || strings.HasPrefix(c.line(), "limactl shell") && strings.Contains(c.line(), " "+l.Dirs.Temp+"/devvm-oci.")
	}
	if !started || !ran {
		t.Errorf("started %v, ran its script in %s %v: %q", started, l.Dirs.Temp, ran, f.lines())
	}
	// The image's code, root in the VM, left a folder no one can read.
	v.shut(v.out())
	v.cleanUp()
	v.gone()
}

// A cleanup that can't delete the conversion's folder names it and says
// why, in the run log too.
func TestConvertFolderKept(t *testing.T) {
	if os.Geteuid() == 0 {
		skiptest.Skip(t, skiptest.Root(), "it needs a folder it can't delete from, and root deletes from one of any mode")
	}
	v := newConverting(t)
	v.f.fail = []string{"limactl shell"}
	if _, err := v.convert(t.Context()); msg.IDOf(err) == "" {
		t.Fatalf("convert: %v, want its script's failure", err)
	}
	out := filepath.Dir(v.out())
	// Nothing can be deleted from the folder it's in.
	if err := os.Chmod(v.l.Dirs.Temp, 0o500); err != nil { //nolint:gosec // the test's own folder
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(v.l.Dirs.Temp, 0o700) }) //nolint:gosec // the test's own folder, made removable again
	v.cleanUp()
	var kept []msg.M
	for _, m := range v.warned.Messages() {
		if m.ID() == "temp_kept" {
			kept = append(kept, m)
		}
	}
	if len(kept) != 1 || kept[0].Value("path") != out || !strings.Contains(kept[0].Value("reason"), syscall.EACCES.Error()) {
		t.Fatalf("warned %q, want temp_kept with %s and why", v.warned.Names(), out)
	}
	if !strings.Contains(v.log.String(), kept[0].Names()+"\n") {
		t.Errorf("the run log has %q, want %q", v.log.String(), kept[0].Names())
	}
}

// A Ctrl+C as a conversion that worked cleans up leaves nothing of it,
// whatever modes the image's code left there: its folder goes, and its
// lock, and neither the cleanup nor the run's after it touches a build VM
// that's another conversion's by then.
func TestConvertDoneInterrupted(t *testing.T) {
	v := newConverting(t)
	made := v.f.do
	v.f.do = func(c call) {
		made(c)
		switch {
		case strings.HasPrefix(c.line(), "limactl shell"):
			writeConverted(t, v.out())
		case strings.HasPrefix(c.line(), "limactl delete"):
			delete(v.f.out, "limactl list --json")
		}
	}
	conv, err := v.convert(t.Context())
	if err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	v.shut(conv.dir)
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	// Nor does it reach the limactl that looks for the build VM, which
	// would then be named as kept.
	grouped := &groupRunner{Runner: v.l.Runner}
	v.l.Runner = grouped
	conv.done(ended)
	v.l.Runner = v.f
	if grouped.own == 0 || grouped.shared != 0 {
		t.Errorf("done ran %d commands out of the terminal's group and %d in it, want all out", grouped.own, grouped.shared)
	}
	v.gone()
	if got := v.warned.Names(); len(got) != 0 {
		t.Errorf("warned %q", got)
	}
	unlock, err := v.l.lockOCI(ended)
	if err != nil {
		t.Fatalf("the lock is still held: %v", err)
	}
	defer unlock()
	v.f.out["limactl list --json"] = ociListed
	before := len(v.f.lines())
	v.cleanUp()
	if got := v.f.lines()[before:]; len(got) != 0 {
		t.Errorf("after the lock went, the cleanup ran %q", got)
	}
}

// groupRunner counts the commands its Runner is given in a process group
// of their own, and in devvm's.
type groupRunner struct {
	Runner
	own, shared int
}

func (g *groupRunner) count(cmd *exec.Cmd) {
	if cmd.SysProcAttr != nil && cmd.SysProcAttr.Setpgid {
		g.own++
	} else {
		g.shared++
	}
}

func (g *groupRunner) Run(ctx context.Context, step msg.M, cmd *exec.Cmd) error {
	g.count(cmd)
	return g.Runner.Run(ctx, step, cmd)
}

func (g *groupRunner) Output(cmd *exec.Cmd) ([]byte, error) {
	g.count(cmd)
	return g.Runner.Output(cmd)
}

// A cleanup that can't delete the build VM says it may still run, and
// deletes the conversion's folder all the same. Its limactl, the list's
// and the delete's, is out of the terminal's group, so a Ctrl+C then
// doesn't end it, and one before the cleanup is in it.
func TestConvertVMKept(t *testing.T) {
	v := newConverting(t)
	v.f.fail = []string{"limactl shell", "limactl delete"}
	if _, err := v.convert(t.Context()); msg.IDOf(err) == "" {
		t.Fatalf("convert: %v, want its script's failure", err)
	}
	v.cleanUp()
	v.gone()
	if got, want := v.warned.Names(), []string{"oci_vm_kept vm=" + OCIVM.String()}; !slices.Equal(got, want) {
		t.Errorf("warned %q, want %q", got, want)
	}
	if !strings.Contains(v.log.String(), msg.DeleteFailed(OCIVM).Text()) {
		t.Errorf("the run log has %q", v.log.String())
	}
	for ctx, want := range map[context.Context]bool{t.Context(): false, platform.AsCleanup(t.Context()): true} {
		if a := v.l.limactl(ctx, "list").SysProcAttr; (a != nil && a.Setpgid) != want {
			t.Errorf("in a cleanup %v, limactl's process attributes are %+v", want, a)
		}
	}
}

// The run's cleanup waits for one that done has begun, so the run never
// ends, and devvm with it, with the folder half deleted.
func TestConvertCleanupWaits(t *testing.T) {
	v := newConverting(t)
	v.f.fail = []string{"limactl shell"}
	if _, err := v.convert(t.Context()); msg.IDOf(err) == "" {
		t.Fatalf("convert: %v, want its script's failure", err)
	}
	out := filepath.Dir(v.out())
	begun, second := make(chan struct{}), make(chan error, 1)
	v.f.do = func(c call) {
		if !strings.HasPrefix(c.line(), "limactl delete") {
			return
		}
		go func() {
			close(begun)
			v.cleanups[0](t.Context())
			_, err := os.Lstat(out)
			second <- err
		}()
		<-begun
	}
	v.cleanups[0](t.Context())
	select {
	case <-begun:
	default:
		t.Fatal("the cleanup never deleted the build VM")
	}
	if err := <-second; !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the second returned with the folder still there: %v", err)
	}
}

// A Ctrl+C while a conversion waits for another devvm's deletes its own
// folder, and not the build VM, which is the other's.
func TestConvertInterruptedWaiting(t *testing.T) {
	v := newConverting(t)
	unlock, err := v.l.lockOCI(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	v.f.out["limactl list --json"] = ociListed
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	v.onStatus = func(m msg.M) {
		if m.ID() == "oci_waiting" {
			cancel()
		}
	}
	if _, err := v.convert(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("convert: %v, want it interrupted", err)
	}
	v.cleanUp()
	v.gone()
	if got := v.f.lines(); len(got) != 0 {
		t.Errorf("it ran %q", got)
	}
}

// ociListed is what limactl list prints of a conversion's build VM.
const ociListed = `{"name":"` + string(OCIVM) + `","status":"Stopped"}` + "\n"

// converting runs a conversion on stubs, whose build VM is there once it's
// made, and keeps the cleanups it registers.
type converting struct {
	t        *testing.T
	l        *Lima
	f        *fakeRunner
	warned   *msg.Recorder
	log      strings.Builder
	cleanups []func(context.Context)
	onStatus func(msg.M)
	// downloads are the spec's.
	downloads *backend.Downloads
}

func newConverting(t *testing.T) *converting {
	t.Helper()
	l, f, warned := testLima(t, "linux")
	l.Dirs.Temp = filepath.Join(l.Dirs.Data, "tmp")
	l.User = func() (*user.User, error) { return &user.User{Username: "me", Uid: "501"}, nil }
	v := &converting{t: t, l: l, f: f, warned: warned, onStatus: func(msg.M) {}}
	l.Reporter = &msg.Fake{OnWarn: warned.Add, Log: &v.log, OnStatus: func(m msg.M) { v.onStatus(m) }, OnCleanup: func(c func(context.Context)) func() {
		v.cleanups = append(v.cleanups, c)
		return func() {}
	}}
	f.do = func(c call) {
		if strings.HasPrefix(c.line(), "limactl create") {
			f.out["limactl list --json"] = ociListed
		}
	}
	return v
}

func (v *converting) convert(ctx context.Context) (*converted, error) {
	ref := "debian@sha256:" + strings.Repeat("a", 64)
	return v.l.convert(ctx, backend.ImageSpec{From: &backend.From{Ref: ref, Digest: ref}, Downloads: v.downloads}, origin{yaml: []byte("cpus: 4\n"), conversion: []image.Step{
		{Name: "oci/build.sh", Data: []byte("build\n"), Args: []string{ref}},
	}}, backend.Size{CPUs: 2, MemoryGiB: 4, DiskGiB: 20})
}

// out is the folder the build VM writes.
func (v *converting) out() string {
	v.t.Helper()
	vms, err := filepath.Glob(filepath.Join(v.l.Dirs.Temp, "devvm-oci.*", "vm"))
	if err != nil || len(vms) != 1 {
		v.t.Fatalf("the conversion's folders: %q, %v", vms, err)
	}
	return vms[0]
}

// shut leaves a folder with a file in it in dir that no one can read.
func (v *converting) shut(dir string) {
	v.t.Helper()
	shut := filepath.Join(dir, "shut")
	writeTestFile(v.t, filepath.Join(shut, "f"), "x")
	if err := os.Chmod(shut, 0o000); err != nil {
		v.t.Fatal(err)
	}
}

// cleanUp runs the cleanups as the run's end does, last added first, with
// a context that hasn't ended.
func (v *converting) cleanUp() {
	for _, c := range slices.Backward(v.cleanups) {
		c(v.t.Context())
	}
}

// gone checks that nothing is left of any conversion's temporary work.
func (v *converting) gone() {
	v.t.Helper()
	if left, err := os.ReadDir(v.l.Dirs.Temp); err != nil || len(left) != 0 {
		v.t.Errorf("left %v, %v", left, err)
	}
}

// The conversion's steps are written into its own folder, beside vm/,
// owner-only, and devvm's guest/ca.sh only with the user's CAs; nothing
// else of devvm's files, oci/try.sh included.
func TestWriteScripts(t *testing.T) {
	own := fstest.MapFS{
		"oci/build.sh": {Data: []byte("build\n")}, "oci/bootify.sh": {Data: []byte("bootify\n")},
		"oci/kernel.sh": {Data: []byte("kernel\n")}, "oci/try.sh": {Data: []byte("try\n")},
		"oci/sub/x.sh": {Data: []byte("x\n")}, "guest/ca.sh": {Data: []byte("ca\n")},
		"guest/sync.sh": {Data: []byte("sync\n")}, "base.yaml": {Data: []byte("cpus: 4\n")},
		"prelude.sh": {Data: []byte("prelude\n")}, "layers/devvm-fetch": {Data: []byte("fetch\n")},
	}
	l, _, _ := testLima(t, "darwin")
	l.Assets = own
	l.User = func() (*user.User, error) { return &user.User{Username: "me", Uid: "501"}, nil }
	steps, err := l.convertSteps(&backend.From{Ref: "debian:12", Digest: "debian@sha256:aaaa"})
	if err != nil {
		t.Fatal(err)
	}
	for _, cas := range []bool{false, true} {
		out := t.TempDir()
		oci, guest, err := writeScripts(own, steps, out, cas)
		if err != nil || oci != filepath.Join(out, "oci") || guest != filepath.Join(out, "guest") {
			t.Fatalf("writeScripts = %q, %q, %v", oci, guest, err)
		}
		var got []string
		err = filepath.WalkDir(out, func(path string, e fs.DirEntry, err error) error {
			if err != nil || path == out {
				return err
			}
			fi, err := e.Info()
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(out, path)
			got = append(got, rel+" "+fi.Mode().Perm().String())
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"oci -rwx------", "oci/bootify.sh -rw-------", "oci/build.sh -rw-------", "oci/kernel.sh -rw-------"}
		if cas {
			want = append([]string{"guest -rwx------", "guest/ca.sh -rw-------"}, want...)
		}
		if !slices.Equal(got, want) {
			t.Errorf("cas %v: wrote %q, want %q", cas, got, want)
		}
		// build.sh after the prelude's line, with devvm-fetch's text; the
		// scripts it runs as they are.
		for name, want := range map[string]string{"build.sh": "eval $'prelude\\n'; devvm_fetch_sh=$'fetch'\nbuild\n", "bootify.sh": "bootify\n", "kernel.sh": "kernel\n"} {
			if b, _ := os.ReadFile(filepath.Join(oci, name)); string(b) != want { //nolint:gosec // the test's own folder
				t.Errorf("%s = %q, want %q", name, b, want)
			}
		}
	}
	// devvm's files lacking ca.sh: an error.
	delete(own, "guest/ca.sh")
	if _, _, err := writeScripts(own, steps, t.TempDir(), true); err == nil {
		t.Error("no ca.sh, no error")
	}
}

// build.sh's crane reads an image only Docker has, OUT/image.tar, on its
// input, which it copies whole into a file in $TMPDIR first: the work
// folder, on the build VM's disk, not the VM's /tmp, which is in memory
// and smaller than a large image. build.sh runs as the build runs it,
// after the prelude, in each bash here, with a crane that writes down
// what it got.
func TestExportImageFromDocker(t *testing.T) {
	script, err := image.OwnScript(assets.FS, "oci/build.sh")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	build := filepath.Join(dir, "build.sh")
	write := func(path, data string, mode os.FileMode) {
		t.Helper()
		if err := exectest.WriteFile(path, []byte(data), mode); err != nil {
			t.Fatal(err)
		}
	}
	write(build, string(script), 0o600)
	bashes := []string{}
	for _, b := range []string{"/bin/bash", "bash"} { // macOS's is 3.2
		if p, err := exec.LookPath(b); err == nil && !slices.Contains(bashes, p) {
			bashes = append(bashes, p)
		}
	}
	if len(bashes) == 0 {
		skiptest.Skip(t, skiptest.NoTool("bash"), "it runs oci/build.sh's export_image")
	}
	for i, bash := range bashes {
		out, work := filepath.Join(dir, "out"+strconv.Itoa(i)), filepath.Join(dir, "work"+strconv.Itoa(i))
		for _, d := range []string{out, work} {
			if err := os.Mkdir(d, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		write(filepath.Join(out, "image.tar"), "docker's export\n", 0o600)
		write(filepath.Join(work, "crane"), "#!/bin/sh\nprintf '%s\\n' \"TMPDIR=${TMPDIR:-}\" \"$*\" > seen\ncat >> seen\n", 0o700)
		cmd := exec.CommandContext(t.Context(), bash, "-c", `source "$1" && out=$2 && cd "$3" && export_image - rootfs.tar`, "-", build, out, work) //nolint:gosec // the test's own bash and the repo's own script
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "TMPDIR=/tmp"}
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: export_image: %v: %s", bash, err, b)
		}
		got, _ := os.ReadFile(filepath.Join(work, "seen")) //nolint:gosec // the test's own folder
		if want := "TMPDIR=" + work + "\nexport - rootfs.tar\ndocker's export\n"; string(got) != want {
			t.Errorf("%s: crane got %q, want %q", bash, got, want)
		}
	}
}

// writeConverted writes what a good conversion writes into dir.
func writeConverted(t *testing.T, dir string) {
	t.Helper()
	disk := make([]byte, 2048)
	disk[1080], disk[1081] = 0x53, 0xef
	for name, data := range map[string]string{
		"disk.raw": string(disk), "kernel": "k", "initrd": "i",
		"cmdline": "root=/dev/vda rw console=hvc0\n", "libc": "musl\n",
	} {
		writeTestFile(t, filepath.Join(dir, name), data)
	}
}

// convertedDirs are a conversion's vm and kept folders, vm holding what a
// good conversion writes, kept empty, as convert makes them.
func convertedDirs(t *testing.T) (vm, kept string) {
	t.Helper()
	out := t.TempDir()
	vm, kept = filepath.Join(out, "vm"), filepath.Join(out, "kept")
	writeConverted(t, vm)
	if err := os.Mkdir(kept, 0o700); err != nil {
		t.Fatal(err)
	}
	return vm, kept
}

// What a conversion wrote is checked, and what Lima boots is kept in the
// kept folder, which is what converted's dir names; gnu has its glibc
// version.
func TestCheckConverted(t *testing.T) {
	vm, kept := convertedDirs(t)
	if c, err := checkConverted(vm, kept, "node:24"); err != nil || c.libc != "musl" || c.glibc != "" || c.cmdline != "root=/dev/vda rw console=hvc0" || c.dir != kept {
		t.Fatalf("checkConverted = %+v, %v", c, err)
	}
	for _, f := range []string{"disk.raw", "kernel", "initrd"} {
		if fi, err := os.Lstat(filepath.Join(kept, f)); err != nil || !fi.Mode().IsRegular() {
			t.Errorf("kept %s: %v, %v", f, fi, err)
		}
	}
	gnu, gnuKept := convertedDirs(t)
	writeTestFile(t, filepath.Join(gnu, "libc"), "gnu\n")
	writeTestFile(t, filepath.Join(gnu, "glibc"), "2.36\n")
	if c, err := checkConverted(gnu, gnuKept, "node:24"); err != nil || c.libc != "gnu" || c.glibc != "2.36" {
		t.Fatalf("checkConverted (gnu) = %+v, %v", c, err)
	}
}

// A real build's disk is gigabytes and its kernel and initrd megabytes:
// none of them has a cap.
func TestCheckConvertedLarge(t *testing.T) {
	vm, kept := convertedDirs(t)
	for name, size := range map[string]int64{"disk.raw": 20 << 30, "kernel": 64 << 20, "initrd": 64 << 20} {
		if err := os.Truncate(filepath.Join(vm, name), size); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := checkConverted(vm, kept, "node:24"); err != nil {
		t.Fatalf("large files: %v", msg.NamesOf(err))
	}
}

// Whatever the conversion VM leaves in place of one of its files, a link
// to a host file, a FIFO or a text file past its cap, is refused, naming
// the file, without waiting on the FIFO, and the host file is unchanged.
func TestCheckConvertedHostile(t *testing.T) {
	secret := filepath.Join(t.TempDir(), "secret")
	writeTestFile(t, secret, "hostile")
	gnu := func(d string) { writeTestFile(t, filepath.Join(d, "libc"), "gnu\n") }
	type plant struct {
		name, file string
		bad        func(dir string)
	}
	var cases []plant
	for _, f := range []string{"disk.raw", "kernel", "initrd", "cmdline", "libc", "glibc"} {
		replace := func(d string, with func(string) error) {
			if f == "glibc" {
				gnu(d)
			}
			_ = os.Remove(filepath.Join(d, f))
			if err := with(filepath.Join(d, f)); err != nil {
				t.Fatal(err)
			}
		}
		cases = append(cases,
			plant{"a link to a host file", f, func(d string) {
				replace(d, func(p string) error { return os.Symlink(secret, p) })
			}},
			plant{"a FIFO", f, func(d string) {
				replace(d, func(p string) error { return syscall.Mkfifo(p, 0o600) })
			}})
	}
	long := strings.Repeat("\n", maxSmallOutput)
	cases = append(cases,
		plant{"musl, then newlines past the cap", "libc", func(d string) { writeTestFile(t, filepath.Join(d, "libc"), "musl"+long) }},
		plant{"2.36, then newlines past the cap", "glibc", func(d string) {
			gnu(d)
			writeTestFile(t, filepath.Join(d, "glibc"), "2.36"+long)
		}},
		plant{"a command line of its pattern's characters past the cap", "cmdline", func(d string) {
			writeTestFile(t, filepath.Join(d, "cmdline"), strings.Repeat("a", maxSmallOutput+1))
		}})
	for _, c := range cases {
		vm, kept := convertedDirs(t)
		c.bad(vm)
		_, err := checkConverted(vm, kept, "node:24")
		if want := "convert_bad_output file=" + c.file + " from=node:24"; err == nil || msg.NamesOf(err) != want {
			t.Errorf("%s at %s: %v, want %s", c.name, c.file, err, want)
		}
	}
	if data, _ := os.ReadFile(secret); string(data) != "hostile" { //nolint:gosec // the test's own file
		t.Error("the host file changed")
	}
}

// A process the conversion left behind that holds vm/disk.raw open can't
// change what Lima boots once it's checked: converted's dir is kept, and
// on macOS a write through the old file's descriptor, as a qcow2 header,
// doesn't reach the kept disk; on Linux the kept disk is vm's own file,
// renamed, as nothing confines a build there.
func TestCheckConvertedKept(t *testing.T) {
	vm, kept := convertedDirs(t)
	held, err := os.OpenFile(filepath.Join(vm, "disk.raw"), os.O_WRONLY, 0) //nolint:gosec // the test's own file
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Close() }()
	c, err := checkConverted(vm, kept, "node:24")
	if err != nil || c.dir != kept {
		t.Fatalf("checkConverted = %+v, %v", c, err)
	}
	if runtime.GOOS != "darwin" {
		if _, err := os.Lstat(filepath.Join(vm, "disk.raw")); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("vm still holds disk.raw: %v", err)
		}
		return
	}
	if _, err := held.WriteAt([]byte("QFI\xfb"), 0); err != nil {
		t.Fatal(err)
	}
	disk, err := os.ReadFile(filepath.Join(kept, "disk.raw")) //nolint:gosec // the test's own file
	if err != nil || len(disk) < 4 || string(disk[:4]) == "QFI\xfb" {
		t.Errorf("the write reached the kept disk: %q, %v", disk[:min(len(disk), 4)], err)
	}
}

// What a conversion gets wrong is refused, naming the file.
func TestCheckConvertedBad(t *testing.T) {
	for _, c := range []struct {
		name, file string
		bad        func(dir string)
	}{
		{"a folder", "kernel", func(d string) {
			_ = os.Remove(filepath.Join(d, "kernel"))
			_ = os.Mkdir(filepath.Join(d, "kernel"), 0o700)
		}},
		{"a missing file", "initrd", func(d string) { _ = os.Remove(filepath.Join(d, "initrd")) }},
		{"an unknown libc", "libc", func(d string) { writeTestFile(t, filepath.Join(d, "libc"), "gnu\nx\n") }},
		{"gnu without its glibc version", "glibc", func(d string) { writeTestFile(t, filepath.Join(d, "libc"), "gnu\n") }},
		{"gnu with a glibc version that isn't one", "glibc", func(d string) {
			writeTestFile(t, filepath.Join(d, "libc"), "gnu\n")
			writeTestFile(t, filepath.Join(d, "glibc"), "glibc 2.36\n")
		}},
		{"gnu with its glibc version a symlink", "glibc", func(d string) {
			writeTestFile(t, filepath.Join(d, "libc"), "gnu\n")
			writeTestFile(t, filepath.Join(d, "v"), "2.36\n")
			_ = os.Symlink(filepath.Join(d, "v"), filepath.Join(d, "glibc"))
		}},
		{"a command line that could change Lima's config", "cmdline", func(d string) {
			writeTestFile(t, filepath.Join(d, "cmdline"), "root=/dev/vda rw console=hvc0\"\ncopyToHost:\n- guest: /etc/hostname\n")
		}},
		{"an empty command line", "cmdline", func(d string) { writeTestFile(t, filepath.Join(d, "cmdline"), "") }},
		{"a qcow2 disk", "disk.raw", func(d string) { writeTestFile(t, filepath.Join(d, "disk.raw"), "QFI\xfb") }},
		{"a qcow2 header before an ext4 superblock", "disk.raw", func(d string) {
			disk := make([]byte, 2048)
			copy(disk, "QFI\xfb")
			disk[1080], disk[1081] = 0x53, 0xef
			writeTestFile(t, filepath.Join(d, "disk.raw"), string(disk))
		}},
		{"a disk too short for a superblock", "disk.raw", func(d string) { writeTestFile(t, filepath.Join(d, "disk.raw"), string(make([]byte, 1081))) }},
		{"gnu with its glibc version a link to a FIFO", "glibc", func(d string) {
			writeTestFile(t, filepath.Join(d, "libc"), "gnu\n")
			fifo := filepath.Join(t.TempDir(), "fifo")
			if err := syscall.Mkfifo(fifo, 0o600); err != nil {
				t.Fatal(err)
			}
			_ = os.Symlink(fifo, filepath.Join(d, "glibc"))
		}},
	} {
		vm, kept := convertedDirs(t)
		c.bad(vm)
		_, err := checkConverted(vm, kept, "node:24")
		if want := "convert_bad_output file=" + c.file + " from=node:24"; err == nil || msg.NamesOf(err) != want {
			t.Errorf("%s: %v, want %s", c.name, err, want)
		}
	}
}

// Conversions take turns: one waits while another devvm holds the lock,
// under a status line, and takes it once that one lets go; a lock file
// nothing holds, as a devvm that crashed leaves it, is taken at once,
// with none.
func TestLockOCI(t *testing.T) {
	l, _, _ := testLima(t, "darwin")
	var shown msg.Recorder
	var unlock func()
	l.Reporter = &msg.Fake{OnStatus: func(m msg.M) {
		shown.Add(m)
		unlock() // the other devvm finishes
	}}

	writeTestFile(t, l.Dirs.OCIBuildLock(), "")
	unlock, err := l.lockOCI(t.Context())
	if err != nil || len(shown.IDs()) != 0 {
		t.Fatalf("lockOCI on a file nothing holds: %v, shown %q", err, shown.IDs())
	}
	again, err := l.lockOCI(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(shown.IDs(), []string{"oci_waiting"}) {
		t.Errorf("shown: %q", shown.IDs())
	}
	again()
}
