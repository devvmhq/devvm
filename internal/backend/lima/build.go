package lima

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/platform"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/ubuntu"
	"github.com/devvmhq/devvm/internal/vmname"
)

// layoutBuilt refuses what, an image or a VM, in a layout Lima doesn't
// build or make here: anything but legacy, for the callers that have
// let what Lima builds of the slim layout through (buildable, CreateVM).
func layoutBuilt(what string, layout state.ImageLayout) error {
	if layout != state.LegacyLayout {
		return msg.ImageLayoutUnbuilt(Name, layout.String(), what)
	}
	return nil
}

// buildSteps is how many steps the build of spec's instance runs, more
// among them: create or clone, configure (its new ssh port, at each start)
// and start, sudo told to keep the build's own variables and that taken
// out again (backend.Exports' On and Off), each of its recipe's, stop, and
// its config without its shares; with --from, the conversion's first, and
// an image only Docker has its export.
func buildSteps(spec backend.ImageSpec, more int) int {
	steps := 6 + len(spec.Recipe.Steps) + more
	if !spec.Trust.None() {
		steps += 2
	}
	if keepsShares(spec) {
		steps++
	}
	if spec.From != nil {
		steps += ociSteps
		if !spec.Trust.None() {
			steps++
		}
		if !strings.Contains(spec.From.Digest, "@") {
			steps++
		}
	}
	return steps
}

// BuildImage builds the image's instance, devvm-img-<key>, which is then
// the image: base is a VM made from Ubuntu's cloud image with base.yaml's
// settings and base's size (buildSize) (with spec.From, from that image
// converted into a disk: convert), all from its recipe's origin (Origin,
// checked by originOf), a layer a clone of its parent's instance; a slim
// layer is a file instead (buildSlimLayer). None mounts anything from the
// host but spec's Shares, read-only, which the image keeps nothing of. It
// starts confined as spec.Net asks (no port forwards, and on macOS a
// sandbox), runs its recipe's steps in order, and stops.
//
// Until it's built, an interrupted run deletes the instance, in a cleanup
// on the ui stack, and a failed create or clone does before it returns
// (cleanUnfinished). Once it exists,
// a failure keeps it, stopped, for inspection; the next build deletes it
// (it has no record). The registry's guard has checked spec (ImageSpec.Validate). The legacy
// layout is built, and a slim base (buildable, slim.go): its build VM
// goes once its files are taken, and its instance is made again from
// them.
func (l *images) BuildImage(ctx context.Context, spec backend.ImageSpec) (_ backend.Built, err error) {
	if err := buildable(spec); err != nil {
		return backend.Built{}, err
	}
	inst, err := vmname.Image(spec.Key)
	if err != nil {
		return backend.Built{}, err
	}
	if _, err := l.inspect(ctx, inst); err == nil {
		return backend.Built{}, fmt.Errorf("lima: %s exists already", inst)
	} else if !errors.Is(err, backend.ErrNotFound) {
		return backend.Built{}, err
	}
	if spec.SlimLayer() {
		return buildSlimLayer(ctx, l, inst, spec)
	}
	var parent vmname.VM
	if spec.Parent != "" {
		if parent, err = vmname.Image(spec.Parent); err != nil {
			return backend.Built{}, msg.ImageMissing(spec.Parent)
		}
		// Its parent stays as it is: stopped, as clones need.
		parentIn, err := l.inspect(ctx, parent)
		if errors.Is(err, backend.ErrNotFound) {
			return backend.Built{}, msg.ImageMissing(spec.Parent)
		} else if err != nil {
			return backend.Built{}, err
		}
		if backend.Status(parentIn.Status) != backend.StatusStopped {
			if err := l.stop(ctx, parent); err != nil {
				return backend.Built{}, err
			}
		}
	}

	var created atomic.Bool // an interrupt's cleanups may run while this goes on
	remove, unmade := cleanUnfinished(l, spec, inst, &created, func() {})
	defer unmade(ctx)
	// The company proxy, which the build reaches through a proxy of
	// devvm's (buildproxy.go): checked before anything is made.
	host, _, err := buildUpstream(ctx, l.Company, spec.Net)
	if err != nil {
		return backend.Built{}, err
	}
	mounts, err := shareSets(spec.Shares())
	if err != nil {
		return backend.Built{}, err
	}
	ctx = l.WithSteps(ctx, buildSteps(spec, proxySteps(host)+slimSteps(spec, host)))
	var built backend.Built
	var conv *converted
	o, size := origin{}, backend.Size{}
	if spec.Parent == "" {
		// What it's made from is its recipe's origin, as given.
		if o, err = l.originOf(spec.Recipe.Origin, spec.From, spec.SlimBase()); err != nil {
			return backend.Built{}, err
		}
		var want backend.Size
		if want, size, err = l.buildSize(o); err != nil {
			return backend.Built{}, err
		}
		if spec.MemoryGiB > 0 {
			size.MemoryGiB = spec.MemoryGiB
		}
		if spec.From == nil {
			img, err := l.createFromUbuntu(ctx, inst, o.yaml, size, mounts...)
			if err != nil {
				return backend.Built{}, err
			}
			built = backend.Built{Origin: img.String(), Libc: "gnu"}
		} else {
			if conv, err = l.convert(ctx, spec, o, size); err != nil {
				return backend.Built{}, err
			}
			if err := l.create(ctx, msg.Creating(inst), inst, o.yaml, createArgs(inst, convertedImages(conv.dir, conv.cmdline, l.Arch), size, mounts...)); err != nil {
				return backend.Built{}, err
			}
			built = backend.Built{Origin: spec.From.Digest, Libc: conv.libc, Glibc: conv.glibc}
		}
		built.Fitted = backend.Fitted(want, size)
	} else if err := (instanceLock{l.Lima, inst}).run(ctx, msg.CloningImage(image.Name(spec.Image).Parent().String()),
		l.limactl(ctx, layerArgs(parent, inst, mounts...)...), msg.VMCreateFailed(inst)); err != nil {
		return backend.Built{}, err
	}
	created.Store(true)
	defer unshareFailed(ctx, l.Lima, inst, spec, &err)
	// Its proxy ends with it.
	conf, hp, proxyDone, err := buildProxy(ctx, l.Lima, inst, spec.Net)
	if err != nil {
		return backend.Built{}, err
	}
	defer proxyDone(false)
	// A failed start leaves it stopped, with its console logs. Base from
	// Ubuntu's cloud image that doesn't boot says so: the caller may try
	// an older image.
	if err := boot(ctx, &l.machines, inst, nil, spec.Kernel, conf); err != nil {
		if spec.Parent == "" && spec.From == nil && ctx.Err() == nil {
			return backend.Built{}, &backend.BootError{Err: err}
		}
		return backend.Built{}, err
	}
	if conv != nil {
		// Lima copied the converted files in as it started.
		conv.done(ctx)
	}
	// Once it's running, a failure stops it (unless the run was
	// interrupted: then it's deleted).
	failed := func(err error) (backend.Built, error) {
		if ctx.Err() == nil {
			_ = l.stop(ctx, inst)
		}
		return backend.Built{}, err
	}
	if err := buildScripts(ctx, l.Lima, inst, spec, hp); err != nil {
		return failed(err)
	}
	files, err := takeSlim(ctx, l.Lima, inst, spec.Slim)
	if err != nil {
		return failed(err)
	}
	// Flushed first, as a guest that ignores Lima's stop request is
	// stopped hard.
	if err := l.Runner.Run(ctx, msg.M{}, l.limactl(ctx, "shell", "--workdir", "/", inst.String(), "sync")); err != nil {
		return failed(backend.Logged(msg.StopFailed(inst)))
	}
	if err := l.stop(ctx, inst); err != nil {
		return backend.Built{}, err
	}
	proxyDone(true)
	if keepsShares(spec) {
		if err := l.edit(ctx, inst, "--set", ".mounts = []"); err != nil {
			return backend.Built{}, err
		}
	}
	// What its runs left (its sandbox profile, the record of its start)
	// is of no more use: an image's instance never starts again.
	if err := os.RemoveAll(l.Dirs.VM(inst).Dir); err != nil {
		return backend.Built{}, err
	}
	if err := remakeSlim(ctx, l, inst, spec, o.slimYAML, size, files, &created); err != nil {
		return backend.Built{}, err
	}
	if err := readOnlyDisk(l, inst); err != nil {
		return backend.Built{}, err
	}
	remove()
	return built, nil
}

// shareSets are limactl create's or clone's options that mount ss, a
// build's shares, and nothing else, read-only; none for none, as
// --mount-none leaves the VM without a mount.
func shareSets(ss []backend.Share) ([]string, error) {
	if len(ss) == 0 {
		return nil, nil
	}
	set, err := mountsSet(shareMounts(ss))
	if err != nil {
		return nil, err
	}
	return []string{"--set", set}, nil
}

// shareMounts are the mounts of ss, a build's shares: read-only, which
// Lima has the host enforce.
func shareMounts(ss []backend.Share) []mount {
	ms := make([]mount, 0, len(ss))
	for _, s := range ss {
		ms = append(ms, mount{Location: s.Dir, MountPoint: ptr(s.At), Writable: ptr(false)})
	}
	return ms
}

// keepsShares reports whether spec's build VM is the image, with its
// mounts in its config, which are taken out once it's built: a slim image
// is made apart from its build VM.
func keepsShares(spec backend.ImageSpec) bool {
	return len(spec.Shares()) > 0 && spec.Layout == state.LegacyLayout
}

// unshareFailed takes spec's shares out of the config of inst, the build VM
// that a build which failed with *err keeps, stopped, for a look inside.
// Their folders go with the build, and Lima would make each again, empty,
// at the VM's next start. An interrupted build's VM is deleted. The build
// has failed already, so an edit that fails too is only in the run log.
func unshareFailed(ctx context.Context, l *Lima, inst vmname.VM, spec backend.ImageSpec, err *error) {
	if *err == nil || ctx.Err() != nil || len(spec.Shares()) == 0 {
		return
	}
	if err := l.edit(ctx, inst, "--set", ".mounts = []"); err != nil {
		_, _ = fmt.Fprintf(l.LogWriter(), "devvm: %s still names the build's share, whose folder is gone: %v\n", inst, err)
	}
}

// proxySteps is how many steps the build's proxy adds to the count: sudo
// told to keep its variables, and that taken out again; none without one.
func proxySteps(host backend.HostProxy) int {
	if host.None() {
		return 0
	}
	return 2
}

// buildScripts runs a build's steps in its VM (inst) as every builder
// does (backend.RunSteps), with sudo told to keep the build's proxy (hp)
// and its variables around them.
func buildScripts(ctx context.Context, l *Lima, inst vmname.VM, spec backend.ImageSpec, hp backend.HostProxy) error {
	on, off := sudoScripts(hp)
	return backend.RunSteps(ctx, buildVM{l, inst}, spec, backend.Around{On: on, Off: off, Env: proxyExports(hp)})
}

// buildVM is a build VM's steps through limactl shell (backend.Steps).
type buildVM struct {
	l  *Lima
	vm vmname.VM
}

func (b buildVM) Step(ctx context.Context, s image.Step, env []byte) error {
	return b.l.runStep(ctx, b.vm, s, env)
}

func (b buildVM) Script(ctx context.Context, s backend.Script, root bool) error {
	return b.l.runScript(ctx, b.vm, s, root)
}

func (b buildVM) In(ctx context.Context, s backend.Script, dir string) error {
	return b.l.runIn(ctx, b.vm, s, dir)
}

func (b buildVM) Exec(ctx context.Context, argv []string, o backend.ExecOpts) error {
	return b.l.Exec(ctx, b.vm, argv, o)
}

func (b buildVM) Log() io.Writer { return b.l.LogWriter() }

// MountsShares is true: Lima mounts them (shareSets).
func (b buildVM) MountsShares() bool { return true }

func (b buildVM) VM() vmname.VM { return b.vm }

// limaImage is an entry in a Lima config's images: a disk image, or a
// disk with the kernel and initrd Lima boots directly.
type limaImage struct {
	Location string      `json:"location"`
	Arch     string      `json:"arch"`
	Digest   string      `json:"digest,omitempty"`
	Kernel   *limaKernel `json:"kernel,omitempty"`
	Initrd   *limaFile   `json:"initrd,omitempty"`
}

type limaKernel struct {
	Location string `json:"location"`
	Cmdline  string `json:"cmdline"`
}

type limaFile struct {
	Location string `json:"location"`
}

// convertedImages are a --from base's images: base.yaml's settings
// booting the converted disk in dir with its kernel (and cmdline) and
// initrd.
func convertedImages(dir, cmdline, goarch string) []limaImage {
	return []limaImage{{
		Location: filepath.Join(dir, "disk.raw"), Arch: limaArch(goarch),
		Kernel: &limaKernel{Location: filepath.Join(dir, "kernel"), Cmdline: cmdline},
		Initrd: &limaFile{Location: filepath.Join(dir, "initrd")},
	}}
}

// layerArgs are limactl clone's arguments for a layer's instance (inst):
// a clone of its parent's, with nothing from the host mounted but what
// opts' --set gives it (shareSets).
func layerArgs(parent, inst vmname.VM, opts ...string) []string {
	return append(append([]string{"clone", "--tty=false", "--mount-none"}, opts...), parent.String(), inst.String())
}

// createFromUbuntu creates a VM from Ubuntu's cloud image, the one pinned
// on this machine, which base's origin holds, with yaml's settings
// (base.yaml) and nothing from the host mounted, or the mounts a --set in
// opts gives it (--set applies after --mount-none). It returns the image
// it used, by its address: Lima gets devvm's own copy (LocalImage). It
// gets size's CPUs, memory and disk (buildSize's).
func (l *images) createFromUbuntu(ctx context.Context, vm vmname.VM, yaml []byte, size backend.Size, opts ...string) (ubuntu.Image, error) {
	img, err := l.pinnedImage()
	if err != nil {
		return ubuntu.Image{}, err
	}
	at, err := l.LocalImage(ctx, img)
	if err != nil {
		return ubuntu.Image{}, err
	}
	images := []limaImage{{Location: at, Arch: limaArch(l.Arch), Digest: img.Digest}}
	if err := l.create(ctx, msg.CreatingFromUbuntu(vm), vm, yaml, createArgs(vm, images, size, opts...)); err != nil {
		return ubuntu.Image{}, err
	}
	return img, nil
}

// createArgs are limactl create's arguments for a VM booting images, with
// nothing from the host mounted but what opts' --set gives it, size's CPUs
// and memory, its disk unless that's zero (Lima's own then), and the rest
// of base.yaml's settings, which create gives it on its standard input
// (-).
func createArgs(vm vmname.VM, images []limaImage, size backend.Size, opts ...string) []string {
	args := append([]string{"create", "--tty=false", "--mount-none", "--name=" + vm.String(), "--set", ".images = " + yqJSON(images)}, opts...)
	args = append(args, "--cpus="+strconv.Itoa(size.CPUs), "--memory="+gibString(size.MemoryGiB))
	if size.DiskGiB > 0 {
		args = append(args, "--disk="+gibString(size.DiskGiB))
	}
	return append(args, "-")
}

// create runs limactl create with args (createArgs) as step, yaml
// (base.yaml, as base's origin has it) on its standard input: no copy of
// it on disk.
func (l *images) create(ctx context.Context, step msg.M, vm vmname.VM, yaml []byte, args []string) error {
	cmd := l.limactl(ctx, args...)
	cmd.Stdin = bytes.NewReader(yaml)
	return instanceLock{l.Lima, vm}.run(ctx, step, cmd, msg.VMCreateFailed(vm))
}

// limaArch is Lima's name for a Go architecture.
func limaArch(goarch string) string {
	switch goarch {
	case "arm64":
		return "aarch64"
	case "amd64":
		return "x86_64"
	}
	return goarch
}

// runScript runs a script in the VM, fed on its standard input to bash as
// the VM's user, or with root to sh as root: a build's Trust scripts, of
// which an empty one isn't run.
func (l *images) runScript(ctx context.Context, vm vmname.VM, s backend.Script, root bool) error {
	cmd := l.limactl(ctx, "shell", vm.String(), "bash", "-s")
	if root {
		if len(s.Data) == 0 {
			return nil
		}
		cmd = l.limactl(ctx, "shell", "--workdir", "/", vm.String(), "sudo", "sh", "-s")
	}
	cmd.Stdin = bytes.NewReader(s.Data)
	if err := l.Runner.Run(ctx, msg.RunningScript(s.Name, shown(ctx, vm)), cmd); err != nil {
		return backend.Logged(msg.ScriptFailed(s.Name, vm))
	}
	return nil
}

// runIn runs a build's root script, fed to sh on its standard input, as
// root in a chroot of dir (a slim base's root): an empty one isn't run.
func (l *images) runIn(ctx context.Context, vm vmname.VM, s backend.Script, dir string) error {
	if len(s.Data) == 0 {
		return nil
	}
	cmd := l.limactl(ctx, chrootArgv(vm, dir, "sh", nil)...)
	cmd.Stdin = bytes.NewReader(s.Data)
	if err := l.Runner.Run(ctx, msg.RunningScript(s.Name, shown(ctx, vm)), cmd); err != nil {
		return backend.Logged(msg.ScriptFailed(s.Name, vm))
	}
	return nil
}

// runStep runs a recipe's step in the VM: its script after env (the
// build's own exports, which the image keeps nothing of), fed on its
// standard input to bash with its arguments, as the VM's user, as root,
// or as root in a chroot of its Chroot (chrootArgv).
func (l *images) runStep(ctx context.Context, vm vmname.VM, s image.Step, env []byte) error {
	argv := []string{"shell", vm.String(), "bash", "-s"}
	if s.Root {
		argv = []string{"shell", "--workdir", "/", vm.String(), "sudo", "bash", "-s"}
	}
	if len(s.Args) > 0 {
		argv = slices.Concat(argv, []string{"--"}, s.Args)
	}
	if inRoot(s) {
		argv = chrootArgv(vm, s.Chroot, "bash", s.Args)
	}
	cmd := l.limactl(ctx, argv...)
	cmd.Stdin = bytes.NewReader(slices.Concat(env, s.Data))
	if err := l.Runner.Run(ctx, msg.RunningScript(s.Name, vm.String()), cmd); err != nil {
		if e, ok := errors.AsType[*exec.ExitError](err); ok {
			switch {
			case e.ExitCode() == backend.ExitUnreachable:
				return backend.Logged(msg.BuildSourcesUnreachable(s.Name, vm))
			case e.ExitCode() == backend.ExitSnapshotUnreachable && s.Name == backend.SlimBuildScript && !inRoot(s):
				// Only slim/build.sh's own exit says so: a layer's or a
				// feature's 76 is any tool's (EX_PROTOCOL).
				return backend.Logged(msg.BuildSnapshotUnreachable(s.Name, vm))
			case e.ExitCode() == backend.ExitKernelOutput && s.Name == backend.SlimLayerCheck && !inRoot(s):
				return backend.Logged(msg.LayerKernelOutput(vm))
			}
		}
		return backend.Logged(msg.ScriptFailed(s.Name, vm))
	}
	return nil
}

// cleanUnfinished deletes what an unfinished build of spec's image, in
// inst, leaves: the instance (unfinished), then what else there is, with
// rest. The build defers failed, which deletes it when the build returns
// before made, while the build still holds the image's lock. Any later, a
// devvm that waited for the lock may be building the image: it names its
// instance and files the same, and with another Lima home it never sees
// this one. The run's cleanup deletes it on an interrupt, and tries again
// when the instance is still there after failed, or Lima can't say,
// holding the lock meanwhile (spec's Hold). Once failed has deleted it,
// one there at the run's end is another devvm's, and stays. remove ends
// both, once the build is done.
func cleanUnfinished(l *images, spec backend.ImageSpec, inst vmname.VM, made *atomic.Bool, rest func()) (remove func(), failed func(ctx context.Context)) {
	built := false
	drop := l.AddCleanup(func(ctx context.Context) {
		if made.Load() && !l.Interrupted() {
			return
		}
		if spec.Hold != nil {
			release, ok := spec.Hold(ctx)
			if !ok {
				return
			}
			defer release()
		}
		l.unfinished(ctx, inst)
		rest()
	})
	remove = func() {
		built = true
		drop()
	}
	failed = func(ctx context.Context) {
		if built || made.Load() || l.Interrupted() {
			return
		}
		// A Ctrl+C meanwhile doesn't end it part-way: what's left of the
		// instance then would wait for the run's cleanup, past the lock.
		ctx = platform.AsCleanup(context.WithoutCancel(ctx))
		l.unfinished(ctx, inst)
		rest()
		if _, err := l.inspect(ctx, inst); errors.Is(err, backend.ErrNotFound) {
			drop()
		}
	}
	return remove, failed
}

// unfinished deletes an image's instance whose build didn't finish: on an
// interrupt, or when its create or clone failed.
func (l *images) unfinished(ctx context.Context, inst vmname.VM) {
	if _, err := l.inspect(ctx, inst); err != nil {
		return // never created, or Lima can't say: nothing devvm can delete
	}
	if l.Interrupted() {
		l.Info(msg.InterruptedImage(inst))
	} else {
		l.Info(msg.UnfinishedImage(inst))
	}
	_ = l.delete(ctx, inst)
}

// buildSize is base's size: its own CPUs and memory (backend.BaseCPUs,
// backend.BaseMemoryGiB) as want, and got, them fitted to the host
// (backend.FitCPUs, backend.FitMemory), so a host with fewer CPUs gets
// its own count and one that base's memory would leave less than 2 GiB
// gets half its memory, with o's disk. Images built from base, and their
// VMs, keep got.
func (l *images) buildSize(o origin) (want, got backend.Size, err error) {
	want = backend.Size{CPUs: backend.BaseCPUs, MemoryGiB: backend.BaseMemoryGiB}
	host, err := l.Memory()
	if err != nil {
		return want, got, err
	}
	got = backend.Size{
		CPUs: backend.FitCPUs(want.CPUs, l.CPUs()), MemoryGiB: backend.FitMemory(want.MemoryGiB, host),
		DiskGiB: o.diskGiB,
	}
	return want, got, nil
}
