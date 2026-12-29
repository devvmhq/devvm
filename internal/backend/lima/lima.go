// Package lima is the Lima backend: VMs run by limactl, in a Lima home of
// devvm's own. On macOS VMs run on Apple's Virtualization framework and are
// confined with Seatbelt (sandbox-exec); on Linux they run on QEMU and are
// confined with QEMU's restrict=on, through a wrapper (devvm _qemu).
package lima

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/daemon"
	"github.com/devvmhq/devvm/internal/fetch"
	"github.com/devvmhq/devvm/internal/from"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/platform"
	"github.com/devvmhq/devvm/internal/ports"
	"github.com/devvmhq/devvm/internal/safefile"
	"github.com/devvmhq/devvm/internal/settings"
	"github.com/devvmhq/devvm/internal/shell"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/ubuntu"
	"github.com/devvmhq/devvm/internal/vmname"
)

// Name is the backend's name.
const Name = "lima"

// sshTimeout is how long a VM that Lima says is running, after a start
// Lima reports as failed, gets to answer over ssh.
const sshTimeout = 60 * time.Second

// driverWait is how long a stop waits for a hostagent to start its
// driver: QEMU, on a slow host (nested virtualization), takes seconds.
const driverWait = 30 * time.Second

// forceWait is how long a slim VM's forced stop gets on macOS, where
// Lima parses its disks once its processes are gone: a header there that
// names a FIFO would hold it for good.
const forceWait = 60 * time.Second

// Lima is the backend. New sets every field; tests change them. Its own
// methods are Name, Caps and what its roles share (limactl, inspect…);
// the rest are its roles', host, images, machines and housekeeping, each
// a type of its own over this Lima (withRoles), as backend.Backend's
// roles are.
type Lima struct {
	host
	images
	machines
	housekeeping
	conversion

	Dirs   paths.Dirs
	Runner Runner
	// OS and Arch are the host's, as Go names them: how VMs are confined
	// (Seatbelt on darwin, QEMU on linux) and which QEMU Lima runs.
	OS, Arch string
	// Self is devvm's binary, which the QEMU wrapper and a build's proxy
	// run.
	Self string
	// Spawn starts a build's proxy, a process that can outlive devvm,
	// and returns it (daemon.Spawn); Tick is how often it's looked at
	// while it starts, ten times at most.
	Spawn func(daemon.Cmd) (*daemon.Handle, error)
	Tick  time.Duration
	// Assets holds devvm's own files (assets.FS): base.yaml and the
	// conversion's oci/ scripts, which Origin puts in base's recipe and
	// BuildImage runs from there, and guest/ca.sh for a conversion with
	// the user's CAs.
	Assets fs.FS
	// SSHTimeout is how long a degraded start waits for ssh.
	SSHTimeout time.Duration
	// DriverWait is how long Stop waits for a hostagent starting its
	// driver before it stops the VM with --force.
	DriverWait time.Duration
	// ForceWait is how long a slim VM's forced stop gets on macOS
	// (slimDisks.stopVM).
	ForceWait time.Duration
	// SameVolume reports whether two files are on one volume, where a
	// disk import clones (sameVolume, when nil).
	SameVolume func(a, b string) bool
	// Reflink clones a file or fails (platform.Reflink, when nil), and
	// StatFolder says whether a folder's volume makes clones
	// (platform.StatFolder, when nil): how a slim layer's file is made
	// (slimStacks).
	Reflink    func(src, dst string, perm os.FileMode) error
	StatFolder func(dir string) (platform.FolderStat, error)
	// FreeSpace returns the free space on the volume holding a path
	// (platform.Host's), which a slim layer's file is checked against;
	// nothing is checked when nil.
	FreeSpace func(path string) (uint64, error)
	// Getenv reads the environment (the proxy settings, USER).
	Getenv func(string) string
	// SandboxOpen is folders a start's sandbox profile on macOS opens to
	// the hostagent, read-write, beyond its own: the stubs' in tests,
	// where sandbox-exec runs the stub limactl (a test build's
	// DEVVM_SANDBOX_OPEN, registry.Overrides). A release opens none.
	SandboxOpen []string
	// Processes lists the pids of every running process
	// (platform.Processes), and ProcessArgs returns one's arguments
	// (platform.ProcessArgs): how a VM's hostagent is found, never by what
	// its pid files say (pidfiles.go).
	Processes   func() ([]int, error)
	ProcessArgs func(pid int) ([]string, error)
	// ProcessStart returns when a running process started
	// (platform.ProcessStart): which of the processes with a VM's
	// hostagent's arguments its start started (recordStart).
	ProcessStart func(pid int) (string, error)
	// ProcessParent returns a running process's parent's pid
	// (platform.ProcessParent): the hostagent is the child of devvm's own
	// limactl start (recordStart).
	ProcessParent func(pid int) (int, error)
	// Signal sends a process a signal (daemon.Signal): a VM's hostagent
	// that its pid files can't be written for (vmPIDs.pin).
	Signal func(pid int, sig syscall.Signal) error
	// Company is the company proxy builds go through (buildUpstream).
	Company *settings.CompanyProxy
	// Ports chooses a build VM's ssh port (ports.Allocator.Build), which
	// no VM's state records.
	Ports ports.Allocator
	// Ubuntu finds Ubuntu's cloud image for base, which PinOrigin pins,
	// at UbuntuURL, where Ubuntu's dated releases are listed
	// (ubuntu.DefaultURL, unless a test build moves it). UbuntuRelease is
	// the dated release a test build pins in place of the newest: e2e's,
	// so its runs keep their images.
	Ubuntu        Finder
	UbuntuURL     string
	UbuntuRelease string
	// LocalImage is the pinned cloud image as the file Lima is given
	// (localImage: devvm's own download, through ImageClient).
	LocalImage  func(ctx context.Context, img ubuntu.Image) (string, error)
	ImageClient *fetch.Client
	// Roots is the CAs the cloud image's lookups and download trust: the
	// user's (internal/trust's, which a backend doesn't read) with this
	// machine's own; nil, or a nil pool, for this machine's alone.
	Roots func() (*x509.CertPool, error)
	// trusted makes ImageClient and finderClient, the Finder's, trust
	// Roots, once (trust).
	trusted      func() error
	finderClient *fetch.Client
	// Templates is the folder of the installed Lima's own templates,
	// whose cloud images devvm gc --caches never frees from Lima's
	// cache, as Lima's own VMs start from them (limaTemplates).
	Templates func() string
	// Memory returns the host's memory in bytes.
	Memory func() (uint64, error)
	// CPUs returns the host's CPU count.
	CPUs func() int
	// MacOS returns macOS's version, "" when unknown.
	MacOS func() string
	// KVM is Linux's KVM device: /dev/kvm, unless a test build stands in
	// for it.
	KVM string
	// Pins reports whether this host pins paths in QEMU's namespace (nil),
	// or why not: probePins, once, unless a test build stands in for it.
	Pins func() error
	// DockerRunning reports whether Docker runs, for --from images only
	// it has.
	DockerRunning func(ctx context.Context) bool
	// User is the host's user, whom a --from base's conversion makes the
	// image's user (user.Current).
	User func() (*user.User, error)
	// networks is held while Lima makes networks.yaml (networksFile).
	networks chan struct{}
	// logs keeps the build VMs' logs to their cap (keepLogs).
	logs *logKeepers
	// Reporter is where the backend prints what it's doing, numbers its
	// logged commands' steps, and the run's cleanup stack. Lima's own
	// Warn says where the run log has more too.
	msg.Reporter
}

// Lima's roles, each with the Lima it's part of: its fields, and the
// other roles' methods.
type (
	host         struct{ *Lima } // backend.Host
	images       struct{ *Lima } // backend.Images
	machines     struct{ *Lima } // backend.Machines
	housekeeping struct{ *Lima } // backend.Housekeeping
)

var _ backend.Backend = (*Lima)(nil)

// withRoles returns l with its roles, each on l.
func withRoles(l *Lima) *Lima {
	l.host, l.images, l.machines, l.housekeeping, l.conversion = host{l}, images{l}, machines{l}, housekeeping{l}, conversion{l}
	return l
}

// New returns the Lima backend for devvm's folders and its own files
// (assets), on r, sizing base to host, finding Ubuntu's cloud image at
// ubuntuURL (ubuntu.DefaultURL when it's "") on n, through the company
// proxy cp, which builds go through too (nil for the one its Getenv and
// config.toml name, without config.toml's password).
func New(d paths.Dirs, assets fs.FS, r msg.Reporter, host platform.Host, ubuntuURL string, n fetch.Net, cp *settings.CompanyProxy) *Lima {
	ubuntuURL = strings.TrimRight(cmp.Or(ubuntuURL, ubuntu.DefaultURL), "/")
	self, err := os.Executable()
	if err == nil {
		if r, rerr := filepath.EvalSymlinks(self); rerr == nil {
			self = r
		}
	}
	finder := ubuntu.New(n, assets, ubuntuURL)
	finder.CAs = d.TrustedCAs()
	if t := finder.Client.Transport(); t != nil {
		t.Proxy = cp.Route
	}
	l := withRoles(&Lima{
		Dirs: d, Runner: logRunner{r.LoggedCmd}, OS: runtime.GOOS, Arch: runtime.GOARCH, Company: cp, Ports: ports.Allocator{Dirs: d, Listening: ports.Listening},
		Self: self, Spawn: daemon.Spawn, Tick: 500 * time.Millisecond, Assets: assets, SSHTimeout: sshTimeout, DriverWait: driverWait, ForceWait: forceWait, Getenv: os.Getenv,
		Ubuntu: finder, UbuntuURL: ubuntuURL, Memory: host.Memory, CPUs: host.CPUs, FreeSpace: host.FreeSpace,
		MacOS: platform.MacOSVersion, KVM: "/dev/kvm", Processes: platform.Processes, ProcessArgs: platform.ProcessArgs, ProcessStart: platform.ProcessStart, ProcessParent: platform.ProcessParent, Signal: daemon.Signal,
		DockerRunning: from.DockerRunning,
		User:          user.Current,
		Templates:     limaTemplates,
		networks:      make(chan struct{}, 1),
		logs:          &logKeepers{stops: map[vmname.VM]func(){}},
		Reporter:      r,
	})
	if l.Company == nil {
		l.Company = settings.NewCompanyProxy(d, func(k string) string { return l.Getenv(k) }, nil)
	}
	l.LocalImage, l.ImageClient, l.finderClient = l.localImage, ubuntu.NewImageClient(n), finder.Client
	if t := l.ImageClient.Transport(); t != nil {
		t.Proxy = l.Company.Route
	}
	l.trusted = sync.OnceValue(func() error { return trustRoots(l.Roots, l.ImageClient, l.finderClient) })
	// The probe runs devvm's own _qemu probe: a test binary in its place
	// has none.
	l.Pins = sync.OnceValue(func() error {
		if filepath.Base(l.Self) != "devvm" {
			return errors.ErrUnsupported
		}
		return probePins(l.Self)
	})
	return l
}

// Warn prints a warning, and where the run log has more.
func (l *Lima) Warn(m msg.M) {
	l.Reporter.Warn(m)
	l.LogNote()
}

// Name returns lima.
func (l *Lima) Name() string { return Name }

// Origin is what Lima makes base from, which BuildImage is given back:
// the Ubuntu cloud image pinned on this machine (PinOrigin; "" before
// one is), which a --from conversion's VM boots too, with f, the
// conversion's scripts (convertSteps), then base's disk in GiB, then
// base.yaml, the other settings limactl create reads, and for a slim
// base (layout's, from Ubuntu) slim.yaml. Base's disk is limactl create's
// --disk: backend.ImageDiskGiB for a legacy base; a slim base's names
// backend.BaseDiskGiB, which only its key and the kernel bundle's hash,
// as its image's instance gets its template's (makeSlim). slim.yaml is
// what a slim base's image's instance and every VM made from it get in
// base.yaml's place. Base's CPUs and memory
// aren't in it: they're fitted to the host, and don't change what the
// image holds.
func (l *images) Origin(f *backend.From, layout state.ImageLayout) ([]image.Step, error) {
	pin, _, err := l.pinned()
	if err != nil {
		return nil, err
	}
	steps := []image.Step{{Name: originUbuntu, Args: []string{pin}}}
	if f != nil {
		conv, err := l.convertSteps(f)
		if err != nil {
			return nil, err
		}
		steps = append(steps, conv...)
	}
	yaml, err := fs.ReadFile(l.Assets, originConfig)
	if err != nil {
		return nil, err
	}
	// A slim base's image is its template's size, whatever its recipe
	// names, which stays BaseDiskGiB so its key and the kernel bundle's
	// don't move; a legacy base's disk is ImageDiskGiB.
	legacy := layout != state.SlimLayout || f != nil
	disk := float64(backend.BaseDiskGiB)
	if legacy {
		disk = backend.ImageDiskGiB
	}
	steps = append(steps,
		image.Step{Name: originDisk, Args: []string{gibString(disk)}},
		image.Step{Name: originConfig, Data: yaml})
	if legacy {
		return steps, nil
	}
	slim, err := fs.ReadFile(l.Assets, slimConfig)
	if err != nil {
		return nil, err
	}
	// A slim base's image key leaves out what only its build VM uses: the
	// cloud image and base.yaml. Base's disk and slim.yaml make its
	// image's instance.
	for i := range steps {
		steps[i].BuildVM = steps[i].Name == originUbuntu || steps[i].Name == originConfig
	}
	return append(steps, image.Step{Name: slimConfig, Data: slim}), nil
}

// The names of Lima's origin steps: the Ubuntu image's pin, base's disk,
// base.yaml, and a slim base's slim.yaml.
const (
	originUbuntu = "ubuntu-image"
	originDisk   = "disk"
	originConfig = "base.yaml"
	slimConfig   = "slim.yaml"
)

// origin is base's origin steps as BuildImage runs them.
type origin struct {
	yaml       []byte       // base.yaml, for limactl create
	slimYAML   []byte       // a slim base's slim.yaml, for its image's instance; nil for any other
	diskGiB    float64      // base's disk, limactl create's --disk
	conversion []image.Step // with --from, the conversion's (convertSteps); nil without
}

// readOrigin reads base's origin steps as Origin writes them, checking
// none: what they hold, and the cloud image they pin ("" for none).
func readOrigin(steps []image.Step) (o origin, pin string, err error) {
	for _, s := range steps {
		switch {
		case s.Name == originUbuntu && len(s.Args) == 1:
			pin = s.Args[0]
		case s.Name == originDisk && len(s.Args) == 1:
			// Read as Origin wrote it (gibString), with the check every size in GiB has.
			if o.diskGiB, err = settings.GiB(originDisk, s.Args[0]); err != nil {
				return origin{}, "", fmt.Errorf("lima: base's recipe has the disk size %q: %w", s.Args[0], err)
			}
		case s.Name == originConfig:
			o.yaml = s.Data
		case s.Name == slimConfig:
			o.slimYAML = s.Data
		case strings.HasPrefix(s.Name, "oci/"):
			o.conversion = append(o.conversion, s)
		}
	}
	return o, pin, nil
}

// originOf reads base's origin steps from its recipe, as Origin makes
// them: the Ubuntu image they pin must be the one pinned on this machine,
// with f, the conversion's must be there, converting f, and slim.yaml
// must be there for a slim base (slim) and for nothing else.
func (l *images) originOf(steps []image.Step, f *backend.From, slim bool) (origin, error) {
	want, ok, err := l.pinned()
	if err != nil {
		return origin{}, err
	}
	if !ok {
		return origin{}, errNoPin
	}
	o, pin, err := readOrigin(steps)
	if err != nil {
		return origin{}, err
	}
	switch {
	case pin != want:
		return origin{}, fmt.Errorf("lima: base's recipe pins Ubuntu %q, not %q", pin, want)
	case o.yaml == nil:
		return origin{}, errors.New("lima: base's recipe has no base.yaml")
	case slim != (o.slimYAML != nil):
		return origin{}, errors.New("lima: base's recipe has slim.yaml for another layout than its own")
	case o.diskGiB <= 0:
		return origin{}, errors.New("lima: base's recipe has no disk size")
	case (f != nil) != (o.conversion != nil):
		return origin{}, errors.New("lima: base's recipe has another conversion than its --from asks for")
	case f == nil:
		return o, nil
	}
	// The conversion's names become its files' names: only its own.
	names := make([]string, len(o.conversion))
	for i, s := range o.conversion {
		names[i] = s.Name
	}
	if args := o.conversion[0].Args; !slices.Equal(names, conversionScripts) || len(args) != convertArgs || args[0] != f.Digest || args[1] != f.Ref {
		return origin{}, fmt.Errorf("lima: base's recipe converts %q with %q", f.Ref, names)
	}
	return o, nil
}

// DiskDirs is devvm's Lima home, which holds every image's and VM's disk.
func (l *host) DiskDirs() []string { return []string{l.Dirs.Lima} }

// Floors is the free space Lima's steps want (backend.Space), measured
// with statfs on macOS (vz, APFS) in the e2e sandbox. Base took 1.1 GiB
// at its peak with Ubuntu's cloud image already in Lima's cache; the
// download adds up to 0.9 GiB, and every feature took base's disk from
// 2.6 to 5.1 GiB (du). The docker layer took 0.6 GiB, a VM up to 0.1 GiB
// with its first launch, and shared tools builds 0.35 GiB at their peak
// for claude, 2.1 for rust and 5.9 for all ten. On Linux hosts (QEMU, not
// measured here) an image's and a tools build VM's disks start as full
// copies of their parent's (2.0 GB as qcow2 without features), while a
// VM's is an overlay of its image's.
func (l *host) Floors() backend.Floors {
	f := backend.Floors{Base: 8 << 30, Image: 2 << 30, VM: 2 << 30, Tools: 3 << 30, PerTool: 512 << 20}
	if l.overlays() {
		f.Image += 6 << 30
		f.Tools += 6 << 30
	}
	return f
}

// Caps is what Lima has: everything, natively, but its ports, which
// devvm's forwarder forwards (ports.go), an emulation reviewed. A new
// feature is listed here by hand: the registry refuses Caps without it.
func (l *Lima) Caps() backend.Caps {
	return backend.Caps{
		backend.FeatureBuildImage:       backend.Native,
		backend.FeatureBuildConfinement: backend.Native,
		backend.FeatureFrom:             backend.Native,
		backend.FeatureBaseDownload:     backend.Native,
		backend.FeatureClone:            backend.Native,
		backend.FeatureProjectMount:     backend.Native,
		backend.FeatureReadOnlyPaths:    l.pinSupport(),
		backend.FeatureMountCache:       l.cacheSupport(),
		backend.FeatureAgentFolders:     backend.Native,
		backend.FeatureToolsShare:       backend.Native,
		backend.FeatureEgressProxy:      backend.Native,
		backend.FeatureSSH:              backend.Native,
		backend.FeaturePorts:            backend.Emulated(true),
		backend.FeaturePortsAll:         backend.Emulated(true),
		backend.FeatureAgentForwarding:  backend.Native,
		backend.FeatureAgentToggle:      backend.Native,
		backend.FeatureCPUs:             backend.Native,
		backend.FeatureMemory:           backend.Native,
		backend.FeatureDisk:             backend.Native,
		backend.FeatureDockerLayer:      backend.Native,
		backend.FeatureNixLayer:         backend.Native,
		backend.FeatureLink:             backend.Native,
	}
}

// pinSupport is how Lima has read-only paths: native on a Linux host whose
// kernel lets devvm pin paths in a user namespace (Pins), QEMU's 9p
// serving the project folder from there; none on macOS, where .git
// protection locks on the host itself, and where the probe fails.
func (l *Lima) pinSupport() backend.Support {
	if l.OS == "linux" && l.Pins != nil && l.Pins() == nil {
		return backend.Native
	}
	return backend.None
}

// cacheSupport is how Lima has the project mount's cache choice: native on
// a Linux host, where QEMU's VMs mount it with 9p, whose cache option is
// the choice; none on macOS, where vz's virtiofs has no such option.
func (l *Lima) cacheSupport() backend.Support {
	if l.OS == "linux" {
		return backend.Native
	}
	return backend.None
}

// sshSocketExtra is what OpenSSH adds to the socket's name while making it.
const sshSocketExtra = 17

// NameMax is the longest VM name whose ssh socket fits: Lima keeps it in
// the VM's folder (<Lima home>/<vm>/ssh.sock) and refuses a path of
// paths.SocketMax characters or more, as the last byte is the NUL.
func (l *host) NameMax() int {
	return max(0, paths.SocketMax-1-sshSocketExtra-len(l.Dirs.Lima)-len("/")-len("/ssh.sock"))
}

// Images lists the keys of the images in devvm's Lima home, and of the
// slim layers' files in devvm's images folder (slimStacks), each once: a
// slim layer being built, or whose build was cut short, can have both.
func (l *images) Images(ctx context.Context) ([]string, error) {
	ins, err := l.list(ctx)
	if err != nil {
		return nil, err
	}
	var keys []string
	for _, in := range ins {
		if k, ok := in.Name.ImageKey(); ok {
			keys = append(keys, k)
		}
	}
	layers, err := slimStacks{l.Lima}.keys()
	if err != nil {
		return nil, err
	}
	for _, k := range layers {
		if !slices.Contains(keys, k) {
			keys = append(keys, k)
		}
	}
	return keys, nil
}

// ImageSize is the disk space of the image's instance folder: its disk
// and Lima's files, and a slim base's root and template in its folder of
// devvm's. On macOS an image's disk is an APFS clone of its parent's, so
// the blocks they share count for both. A slim layer's is what it adds
// (slimStacks.size), as its file shares the rest.
func (l *images) ImageSize(_ context.Context, key string) (int64, error) {
	name, err := vmname.Image(key)
	if err != nil {
		return 0, msg.NotAnImage(vmname.ImagePrefix + key)
	}
	n, err := platform.DiskUsage(l.Dirs.LimaVM(name))
	if exists(l.Dirs.SlimLayers(key)) {
		if errors.Is(err, fs.ErrNotExist) {
			n, err = 0, nil
		}
		n += slimStacks{l.Lima}.size(key)
	}
	if err != nil {
		return 0, err
	}
	return n + platform.Du(l.Dirs.SlimRoot(key)) + platform.Du(l.Dirs.SlimTemplate(key)), nil
}

// ImageDisk is the disk Lima has for the image's instance, in GiB, and a
// slim layer's is its base's, with room for the Docker data the layers
// give a new VM (backend.LayeredDiskGiB).
func (l *images) ImageDisk(ctx context.Context, key string) (float64, error) {
	name, err := vmname.Image(key)
	if err != nil {
		return 0, msg.NotAnImage(vmname.ImagePrefix + key)
	}
	if exists(l.Dirs.SlimLayers(key)) {
		_, stack, err := slimStacks{l.Lima}.on(key)
		if err != nil {
			return 0, err
		}
		if stack != nil {
			return backend.LayeredDiskGiB(stack.Seed()), nil
		}
	}
	in, err := l.inspect(ctx, name)
	if errors.Is(err, backend.ErrNotFound) {
		return 0, fmt.Errorf("image %s: %w", key, fs.ErrNotExist)
	} else if err != nil {
		return 0, err
	}
	return float64(in.Disk) / gib, nil
}

// DeleteImage deletes an image, under a status line. On Linux hosts, an
// image whose disk project VMs are overlays of is refused, and so is a
// slim base whose root another instance boots (slimDisks.users) or that a
// slim layer's image is on, and a slim layer whose file a VM or another
// layer's image reads (slimStacks.users), with what frees it
// (slimStacks.inUse).
func (l *images) DeleteImage(ctx context.Context, key string) error {
	name, err := vmname.Image(key)
	if err != nil {
		return msg.NotAnImage(vmname.ImagePrefix + key)
	}
	defer l.Status(msg.Deleting(name.String()))()
	_, err = l.inspect(ctx, name)
	gone := errors.Is(err, backend.ErrNotFound)
	if err != nil && !gone {
		return err
	}
	// A slim base has its root in its record's folder, which VMs on it
	// boot, whether its instance is there, gone outside devvm, or has a
	// config Lima can't read.
	var boots []vmname.VM
	if exists(l.Dirs.SlimRoot(key)) {
		if boots, err = (slimDisks{l.Lima}).users(ctx, name, key); err != nil {
			return err
		}
	}
	stacks := slimStacks{l.Lima}
	vms, above, err := stacks.users(ctx, key)
	if err != nil {
		return err
	}
	if err := stacks.inUse(key, slices.Concat(boots, vms), above); err != nil {
		return err
	}
	if err := stacks.remove(key); err != nil {
		return err
	}
	if gone {
		return nil
	}
	if l.overlays() {
		users, err := l.overlayUsers(ctx, name)
		if err != nil {
			return err
		}
		if len(users) > 0 {
			return msg.ImageInUse(key, vmname.Join(users, " "))
		}
	}
	return l.delete(ctx, name)
}

// DeleteUnfinished deletes the image's instance, under a status line, and
// nothing in devvm's images folder. What boots a slim base's root or is
// built on it reads that folder, so on macOS nothing keeps the instance. On
// Linux hosts an overlay of its disk does, with what frees it
// (slimStacks.inUse), but not with cut: an overlay names its disk by its
// path, where there was a whole one before, and can't start on this one
// (slimDisks.whole).
func (l *images) DeleteUnfinished(ctx context.Context, key string, cut bool) error {
	name, err := vmname.Image(key)
	if err != nil {
		return msg.NotAnImage(vmname.ImagePrefix + key)
	}
	defer l.Status(msg.Deleting(name.String()))()
	if _, err := l.inspect(ctx, name); errors.Is(err, backend.ErrNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	if !cut && l.overlays() {
		users, err := l.overlayUsers(ctx, name)
		if err != nil {
			return err
		}
		if err := (slimStacks{l.Lima}).inUse(key, users, nil); err != nil {
			return err
		}
	}
	return l.delete(ctx, name)
}

// CreateVM clones the image's instance into a new, stopped VM. On Linux
// hosts the VM's disk is then an overlay of the image's. A slim VM gets
// an ID and disks of its own besides its own one (slimDisks.sets), which
// its first start makes, and on a slim layer it's a clone of its base's
// instance, its layers on its kernel's command line (slimStacks.on).
func (l *machines) CreateVM(ctx context.Context, image string, spec backend.VMSpec) error {
	vm := spec.Name
	if spec.Layout != state.SlimLayout {
		if err := layoutBuilt(vm.String(), spec.Layout); err != nil {
			return err
		}
	}
	if len(vm) > l.NameMax() {
		return msg.LimaHomeTooLong(l.Dirs.Lima, vm)
	}
	from, stack, err := slimStacks{l.Lima}.on(image)
	if err != nil {
		return err
	}
	if stack != nil && !exists(l.Dirs.SlimLayers(image)) {
		return msg.ImageMissing(image)
	}
	src, err := vmname.Image(from)
	if err != nil {
		return msg.ImageMissing(from)
	}
	img, err := l.inspect(ctx, src)
	if errors.Is(err, backend.ErrNotFound) {
		return msg.ImageMissing(from)
	} else if err != nil {
		return err
	}
	// Its disk starts as its image's, which can't shrink, and holds its
	// layers' Docker data from its first boot; devvm fitted it to the
	// image's already (ImageDisk).
	imgDisk := float64(img.Disk) / gib
	if stack != nil {
		imgDisk = max(imgDisk, backend.LayeredDiskGiB(stack.Seed()))
	}
	if want := spec.Size.DiskGiB; want > 0 && want < imgDisk {
		return msg.DiskBelowImage(gibString(imgDisk), gibString(want))
	}
	// The clone has its image's driver and mount type, so its project
	// mount is the one its starts want (projectMount).
	var ms []mount
	if spec.Project != "" {
		ms = append(ms, projectMount(img, spec.Want))
	}
	ms = append(ms, readOnly(spec.AgentDirs)...)
	if spec.Tools != "" {
		ms = append(ms, mount{Location: spec.Tools, MountPoint: ptr(spec.ToolsAt), Writable: ptr(false)})
	}
	mounts, err := mountsSet(ms)
	if err != nil {
		return err
	}
	if backend.Status(img.Status) != backend.StatusStopped {
		if err := l.stop(ctx, src); err != nil {
			return err
		}
	}
	// --mount-none: the image's own mounts (the template's home folder)
	// would otherwise stay. Lima applies --set after it. Its environment
	// and the host's proxy settings too (the image's build turned those
	// off, and a clone keeps its config), so a start without network
	// policy edits nothing (Start).
	args := []string{
		"clone", "--tty=false", src.String(), vm.String(), "--mount-none",
		"--set", mounts,
		"--set", ".ssh.forwardAgent=" + strconv.FormatBool(spec.AgentForwarding),
		"--set", ".ssh.localPort=" + strconv.Itoa(spec.SSHPort),
		"--set", noForwardsSet(),
		"--set", ".propagateProxyEnv=true",
	}
	if len(spec.Env) > 0 {
		args = append(args, "--set", ".env = "+yqJSON(spec.Env))
	}
	slim, err := slimDisks{l.Lima}.sets(vm, img, spec.Layout, stack)
	if err != nil {
		return err
	}
	args = append(args, slim...)
	if err := (instanceLock{l.Lima, vm}).run(ctx, msg.Creating(vm), l.limactl(ctx, args...), msg.VMCreateFailed(vm)); err != nil {
		return err
	}
	if l.overlays() {
		if err := l.overlay(ctx, src, vm, spec.Layout); err != nil {
			return err
		}
	}
	// Its size, which the clone has from its image, where it differs:
	// what's left of the spec's (wantEdits), so its first start edits
	// nothing of it. A slim VM's disk, the base's small template, grows to
	// the default disk when the spec keeps the image's, or to what its
	// layers need.
	in, err := l.inspect(ctx, vm)
	if err != nil {
		return err
	}
	want := spec.Want
	if slim != nil && want.Size.DiskGiB == 0 {
		want.Size.DiskGiB = max(backend.DefaultDiskGiB, imgDisk)
	}
	opts, err := wantEdits(in, want)
	if err != nil || len(opts) == 0 {
		return err
	}
	return l.edit(ctx, vm, opts...)
}

// Stop stops a VM; a stopped one is left as it is. One Lima reports as
// broken, such as a VM whose start was cut short before its hostagent
// answers, is stopped with --force, as limactl stop refuses it. One whose
// hostagent is still starting its driver is waited for first (settled).
// A slim VM on macOS is stopped as its disks allow (slimDisks.stopVM).
func (l *machines) Stop(ctx context.Context, vm vmname.VM) error {
	in, err := l.settled(ctx, vm)
	if err != nil {
		return err
	}
	status := backend.Status(in.Status)
	if status == backend.StatusStopped {
		return nil
	}
	if l.OS == "darwin" && len(slimNamed(in)) > 0 {
		return slimDisks{l.Lima}.stopVM(ctx, in, status == statusBroken)
	}
	var opts []string
	if status == statusBroken {
		opts = []string{"--force"}
	}
	return l.stop(ctx, vm, opts...)
}

// statusBroken is how Lima reports a VM whose hostagent doesn't answer.
const statusBroken backend.Status = "Broken"

// driverPoll is how often settled looks at a VM whose hostagent is
// starting its driver.
const driverPoll = 100 * time.Millisecond

// settled inspects vm, waiting up to DriverWait while its hostagent runs
// without its driver yet: a start cut short, whose hostagent is still
// starting QEMU, which writes its pid file only once it runs. Stopped
// with --force then, the hostagent would go and the QEMU it started would
// run on without it, a VM the next start can't start.
func (l *machines) settled(ctx context.Context, vm vmname.VM) (instance, error) {
	deadline := time.Now().Add(l.DriverWait)
	for {
		in, err := l.inspect(ctx, vm)
		if err != nil || backend.Status(in.Status) != statusBroken || in.HostAgentPID == 0 || in.DriverPID != 0 ||
			!time.Now().Before(deadline) {
			return in, err
		}
		select {
		case <-ctx.Done():
			return in, ctx.Err()
		case <-time.After(driverPoll):
		}
	}
}

// stop stops vm with limactl stop and opts, as Stopping, with its pid
// files pinned (vmPIDs).
func (l *Lima) stop(ctx context.Context, vm vmname.VM, opts ...string) error {
	return vmPIDs{l, vm}.stop(ctx, msg.Stopping(vm), opts...)
}

// Delete deletes a VM, stopping it first, and the disks a slim VM boots
// from after it, which limactl delete leaves: they hold nothing of the
// VM's own, as its every start makes them again.
//
// On macOS, limactl delete parses each additional disk as it goes, so a
// slim VM is stopped first, with --force when its stop fails, as
// limactl delete -f would (slimDisks.stopVM), and its copies' first
// bytes zeroed (zeroHeads) before Lima reads them.
//
// One that a killed devvm's limactl is still making may not be listed yet,
// so that limactl is waited for first.
func (l *machines) Delete(ctx context.Context, vm vmname.VM) error {
	if err := (instanceLock{l.Lima, vm}).settle(ctx); err != nil {
		return err
	}
	in, err := l.inspect(ctx, vm)
	if err != nil {
		return err
	}
	names := slimNamed(in)
	if len(names) > 0 && l.OS == "darwin" {
		if err := l.Stop(ctx, vm); err != nil {
			return err
		}
		if err := (slimDisks{l.Lima}).zeroHeads(names); err != nil {
			return err
		}
	}
	if err := l.delete(ctx, vm); err != nil {
		return err
	}
	return slimDisks{l.Lima}.dropOf(ctx, vm, names)
}

// delete deletes a VM or an image's instance. A build VM (not a project
// VM: an image's, the tools build's) loses its whole folder in devvm's
// data folder too, its sandbox profile and records, and the slim disks
// its config names (slimbuild.go), which limactl delete leaves: on macOS
// it's stopped as a slim VM is and their first bytes zeroed before Lima
// parses them. A project VM's are its Delete's, and its folder its
// teardown's.
func (l *Lima) delete(ctx context.Context, vm vmname.VM) error {
	var names []string
	if !vm.IsProject() {
		in, err := l.inspect(ctx, vm)
		switch {
		case err == nil:
			names = slimNamed(in)
		case !errors.Is(err, backend.ErrNotFound):
			return err
		}
		if len(names) > 0 && l.OS == "darwin" {
			if backend.Status(in.Status) != backend.StatusStopped {
				if err := l.Stop(ctx, vm); err != nil {
					return err
				}
			}
			if err := (slimDisks{l}).zeroHeads(names); err != nil {
				return err
			}
		}
	}
	if err := (instanceLock{l, vm}).delete(ctx); err != nil {
		return err
	}
	if vm.IsProject() {
		return nil
	}
	if err := os.RemoveAll(l.Dirs.VM(vm).Dir); err != nil {
		return err
	}
	return slimDisks{l}.dropOf(ctx, vm, names)
}

// Rename gives a stopped VM's instance its new name by renaming its
// folder, its disk and Lima's files with it; devvm's files for it keep the
// old name. A name too long for the VM's ssh socket is refused first. It
// holds both names' locks (instanceLock), so no command that a killed
// devvm left running writes to either folder; two devvms never rename one
// VM both ways at once, as each has its remake lock.
//
// It isn't limactl rename, which makes the new folder and moves the files
// into it one by one: killed halfway, it leaves neither instance whole.
// The two come to the same, as nothing Lima keeps in a stopped instance's
// folder but its logs and its ssh config, which each start writes, has its
// name. An older devvm used it, so one that was cut short is finished
// (instanceDir.joinTo).
func (l *machines) Rename(ctx context.Context, vm, to vmname.VM) error {
	if len(to) > l.NameMax() {
		return msg.LimaHomeTooLong(l.Dirs.Lima, to)
	}
	for _, name := range []vmname.VM{vm, to} {
		release, err := instanceLock{l.Lima, name}.hold(ctx)
		if err != nil {
			return err
		}
		defer release()
	}
	ins, err := l.list(ctx)
	if err != nil {
		return err
	}
	in, ok := findInstance(ins, vm)
	_, taken := findInstance(ins, to)
	dir, toDir := instanceDir(l.Dirs.LimaVM(vm)), instanceDir(l.Dirs.LimaVM(to))
	switch {
	case !ok:
		return fmt.Errorf("%s: %w", vm, backend.ErrNotFound)
	case taken && dir.partial():
		err = dir.joinTo(toDir)
	case taken:
		return fmt.Errorf("lima: %s exists", to)
	// The remake stops it first.
	case backend.Status(in.Status) != backend.StatusStopped:
		return fmt.Errorf("lima: %s isn't stopped", vm)
	default:
		err = os.Rename(string(dir), string(toDir))
	}
	if err != nil {
		return msg.RenameFailed(to.String(), vm).Because(err)
	}
	return nil
}

// List lists the VMs in devvm's Lima home, without images.
func (l *machines) List(ctx context.Context) ([]backend.Instance, error) {
	ins, err := l.list(ctx)
	if err != nil {
		return nil, err
	}
	var out []backend.Instance
	for _, in := range ins {
		if _, ok := in.Name.ImageKey(); !ok {
			out = append(out, in.backend())
		}
	}
	return out, nil
}

// Inspect returns one VM.
func (l *machines) Inspect(ctx context.Context, vm vmname.VM) (backend.Instance, error) {
	in, err := l.inspect(ctx, vm)
	if err != nil {
		return backend.Instance{}, err
	}
	b := in.backend()
	b.Partial = instanceDir(l.Dirs.LimaVM(vm)).partial()
	return b, nil
}

const gib = 1 << 30

func (in instance) size() backend.Size {
	return backend.Size{CPUs: in.CPUs, MemoryGiB: float64(in.Memory) / gib, DiskGiB: float64(in.Disk) / gib}
}

func (in instance) backend() backend.Instance {
	b := backend.Instance{Name: in.Name, Status: backend.Status(in.Status), Size: in.size()}
	for _, m := range in.Config.Mounts {
		switch {
		case m.agentDir():
			b.AgentDirs = append(b.AgentDirs, m.Location)
		case m.project():
			b.Project = m.at()
			if in.ninep() {
				b.ProjectCache = m.cacheOr()
			}
		}
	}
	b.AgentForwarding = in.Config.SSH.ForwardAgent != nil && *in.Config.SSH.ForwardAgent
	return b
}

// Exec runs argv in the VM, in o.Dir. limactl shell passes each of its
// arguments to the guest's shell quoted; the command devvm builds for it
// (the folder, then o.ColorTerm's COLORTERM when it's set (colorTerm),
// then argv) is quoted word by word too. Its output is argv's alone, never
// what the VM's ~/.profile prints (inGuest). Its output's pipes close a
// second after ctx ends, and a second, or o.Drain, after it ends itself,
// so a child that limactl shell's ssh leaves behind, which holds them,
// never holds the caller past ctx; output cut short then is an error
// (exec.ErrWaitDelay), never a success.
func (l *machines) Exec(ctx context.Context, vm vmname.VM, argv []string, o backend.ExecOpts) error {
	dir := o.Dir
	if dir == "" {
		dir = "/"
	}
	return inGuest(ctx, l, vm, "cd "+shell.Quote(dir)+" && "+colorTerm(o.ColorTerm)+"exec "+shell.QuoteJoin(argv), o)
}

// colorTerm is the guest shell's command that sets COLORTERM to v, quoted,
// before what follows it: nothing for "". limactl shell asks ssh to send
// the host's COLORTERM (SendEnv), but its session rides Lima's shared ssh
// connection, opened without it, so it never arrives
// (https://github.com/lima-vm/lima/issues/2208): this can go once Lima
// sends it, though then any value of the host's arrives, not only the
// ones devvm passes on.
func colorTerm(v string) string {
	if v == "" {
		return ""
	}
	return "export COLORTERM=" + shell.Quote(v) + " && "
}

// sshLogin returns how ssh logs in to a VM, as Lima's own ssh config has
// it: Lima's key alone, by public key, never asking. They're devvm's, not
// that file's, which the VM's hostagent writes: one it took over could
// otherwise have your ssh offer it your agent's keys or ask for a
// password. The rest of Lima's file stays out: it turns host key checks
// off and shares one connection.
func sshLogin() []backend.SSHOption {
	return []backend.SSHOption{
		{Key: "IdentitiesOnly", Value: "yes"},
		{Key: "PreferredAuthentications", Value: "publickey"},
		{Key: "BatchMode", Value: "yes"},
		{Key: "GSSAPIAuthentication", Value: "no"},
		{Key: "Compression", Value: "no"},
		{Key: "Ciphers", Value: `"^aes128-gcm@openssh.com,aes256-gcm@openssh.com"`},
	}
}

// sshConfigMax caps what's read of a VM's ssh.config, which Lima writes in
// a few hundred bytes.
const sshConfigMax = 64 << 10

// SSH returns how ssh reaches a running VM: this machine's loopback at
// the ssh port Lima lists for it, Lima's own key (_config/user), its
// login options (sshLogin), and the user in the ssh config Lima keeps for
// it. The VM's hostagent writes that config at each start, so on macOS a
// hostagent the VM took over could too, and nothing else of it counts.
func (l *machines) SSH(ctx context.Context, vm vmname.VM) (backend.SSHTarget, error) {
	in, err := l.inspect(ctx, vm)
	if err != nil {
		return backend.SSHTarget{}, err
	}
	if backend.Status(in.Status) != backend.StatusRunning {
		return backend.SSHTarget{}, msg.VMNotRunning(vm)
	}
	t := backend.SSHTarget{Host: "127.0.0.1", Port: in.SSHLocalPort, ConfigFile: in.SSHConfigFile, Key: filepath.Join(l.Dirs.Lima, "_config", "user"), Options: sshLogin()}
	if in.SSHConfigFile == "" {
		return t, nil
	}
	// Read through safefile, as a hostagent the VM took over could leave a
	// FIFO or a link there.
	data, err := safefile.Read(in.SSHConfigFile, sshConfigMax, safefile.Opts{})
	if err != nil {
		return backend.SSHTarget{}, err
	}
	s := bufio.NewScanner(bytes.NewReader(data))
	for s.Scan() {
		k, raw, _ := strings.Cut(strings.TrimSpace(s.Text()), " ")
		if strings.EqualFold(k, "user") {
			t.User = strings.Trim(strings.TrimSpace(raw), `"`)
		}
	}
	return t, s.Err()
}

// wantEdits returns limactl edit's options that make a stopped VM (in,
// as limactl list has it) what w wants, none where it already is, after
// checking w (backend.Validate): its CPUs and memory where w sets them,
// its disk where w's is larger (Lima can't shrink one), its project
// folder's mount (a folder that moved, or another cache mode) and its
// agent folder mounts, keeping its other mounts (the tools share) and
// every mount's settings devvm doesn't set, in one --set, and its agent
// forwarding.
func wantEdits(in instance, w backend.Want) ([]string, error) {
	if err := backend.Validate(w, in.backend()); err != nil {
		return nil, err
	}
	cur := in.size()
	var opts []string
	if s := w.Size; s.CPUs > 0 && s.CPUs != cur.CPUs {
		opts = append(opts, "--cpus", strconv.Itoa(s.CPUs))
	}
	if s := w.Size; s.MemoryGiB > 0 && s.MemoryGiB != cur.MemoryGiB {
		opts = append(opts, "--memory", gibString(s.MemoryGiB))
	}
	if s := w.Size; s.DiskGiB > cur.DiskGiB {
		opts = append(opts, "--disk", gibString(s.DiskGiB))
	}
	if ms, same := wantMounts(in, w); !same {
		set, err := mountsSet(ms)
		if err != nil {
			return nil, err
		}
		opts = append(opts, "--set", set)
	}
	if in.backend().AgentForwarding != w.AgentForwarding {
		opts = append(opts, "--set", ".ssh.forwardAgent="+strconv.FormatBool(w.AgentForwarding))
	}
	return opts, nil
}

// wantMounts is the mounts of in as w wants it: those it keeps
// (keptMounts), then its agents' folders (agentMounts). same: in has what w
// asks for already, so nothing is edited and ms are in's own, whatever
// else the user put among them.
func wantMounts(in instance, w backend.Want) (ms []mount, same bool) {
	ms, same = keptMounts(in, w)
	if same && slices.Equal(in.backend().AgentDirs, w.AgentDirs) {
		return in.Config.Mounts, true
	}
	return append(ms, agentMounts(in, w.AgentDirs)...), false
}

// keptMounts is the mounts of in but its agent folders' that a VM as w
// wants keeps: its other mounts (the tools share) as they are, and the
// project mount w wants (projectMount), first when it's new, with what the
// one it replaces had of what devvm doesn't set (mount.over). same: in's
// project mount is already that one, or neither has one.
func keptMounts(in instance, w backend.Want) (ms []mount, same bool) {
	want := projectMount(in, w)
	same = w.Project == "" && in.backend().Project == ""
	var had *mount
	for _, m := range in.Config.Mounts {
		if m.project() {
			had = &m
			same = same || w.Project != "" && m.same(want)
		}
	}
	if w.Project != "" && !same {
		if had != nil {
			ms = append(ms, want.over(*had))
		} else {
			ms = append(ms, want)
		}
	}
	for _, m := range in.Config.Mounts {
		if !m.agentDir() && (!m.project() || w.Project != "" && m.same(want)) {
			ms = append(ms, m)
		}
	}
	return ms, same
}

// agentMounts are the agent folder mounts of dirs, read-only: in's own
// where it has one, with its settings that devvm doesn't set, else a new
// one.
func agentMounts(in instance, dirs []string) []mount {
	var ms []mount
	for _, d := range dirs {
		i := slices.IndexFunc(in.Config.Mounts, func(m mount) bool { return m.agentDir() && m.Location == d })
		if i < 0 {
			ms = append(ms, readOnly([]string{d})...)
			continue
		}
		m := in.Config.Mounts[i]
		m.Writable = ptr(false)
		ms = append(ms, m)
	}
	return ms
}

func gibString(g float64) string { return strconv.FormatFloat(g, 'g', -1, 64) }

// overlays reports whether project VMs' disks are overlays of their
// image's: on Linux hosts, where Lima's QEMU disks are qcow2 files and a
// clone would be a full copy. (On macOS clones are APFS copies, which
// share blocks already.)
func (l *Lima) overlays() bool { return l.OS == "linux" }

func (l *Lima) disk(vm vmname.VM) string { return filepath.Join(l.Dirs.LimaVM(vm), "disk") }

func qemuImg(ctx context.Context, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, "qemu-img", args...) //nolint:gosec // devvm's own arguments
}

// qemuImgInfo is what qemu-img info --output=json says about a disk.
type qemuImgInfo struct {
	Format        string `json:"format"`
	Backing       string `json:"backing-filename"`
	BackingFormat string `json:"backing-filename-format"`
}

// diskInfo reads a disk's format and backing file, sharing it (-U): a
// running VM's QEMU holds its disk's write lock, which refuses qemu-img
// info otherwise. Neither changes while the VM runs.
func (l *Lima) diskInfo(ctx context.Context, path string) (qemuImgInfo, error) {
	var info qemuImgInfo
	out, err := l.Runner.Output(qemuImg(ctx, "info", "-U", "--output=json", path))
	if err != nil {
		return info, fmt.Errorf("qemu-img info %s: %w", path, err)
	}
	return info, json.Unmarshal(out, &info)
}

// overlay replaces vm's copy of src's disk with a qcow2 overlay of it: the
// image's blocks are shared and the VM's disk holds only its changes. A
// legacy disk that isn't qcow2 (Lima's layout changed) is kept as it is.
// A slim VM's (layout's) is of a slim image's disk (slimDisks.format), as
// its format names it.
func (l *machines) overlay(ctx context.Context, src, vm vmname.VM, layout state.ImageLayout) error {
	img, disk := l.disk(src), l.disk(vm)
	if fi, err := os.Stat(img); err != nil || !fi.Mode().IsRegular() {
		if layout == state.SlimLayout {
			return fmt.Errorf("lima: %s has no disk to share", src)
		}
		return nil // no qcow2 disk to share: keep the copy
	}
	var format string
	if layout == state.SlimLayout {
		f, err := slimDisks{l.Lima}.format(ctx, src)
		if err != nil {
			return err
		}
		format = f
	} else {
		info, err := l.diskInfo(ctx, disk)
		if err != nil {
			return backend.Logged(msg.VMCreateFailed(vm))
		}
		if format = "qcow2"; info.Format != format {
			return nil
		}
	}
	if err := os.Remove(disk); err != nil {
		return err
	}
	if err := (instanceLock{l.Lima, vm}).run(ctx, msg.M{},
		qemuImg(ctx, "create", "-q", "-f", "qcow2", "-b", img, "-F", format, disk), msg.VMCreateFailed(vm)); err != nil {
		return err
	}
	return os.Chmod(disk, 0o600) // it may hold tokens: owner only
}

// overlayUsers returns the VMs whose disks are overlays of image's, a
// slim layer's image among them, whose disk is an overlay of its
// parent's.
func (l *images) overlayUsers(ctx context.Context, image vmname.VM) ([]vmname.VM, error) {
	ins, err := l.list(ctx)
	if err != nil {
		return nil, err
	}
	var users []vmname.VM
	for _, in := range ins {
		if in.Name == image {
			continue
		}
		if _, err := os.Stat(l.disk(in.Name)); err != nil {
			continue
		}
		info, err := l.diskInfo(ctx, l.disk(in.Name))
		if err != nil {
			return nil, err
		}
		if info.Backing != "" && filepath.Clean(info.Backing) == l.disk(image) {
			users = append(users, in.Name)
		}
	}
	return users, nil
}
