package lima

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devvmhq/devvm/assets"
	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/exectest"
	"github.com/devvmhq/devvm/internal/fetch"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/platform"
	"github.com/devvmhq/devvm/internal/redact"
	"github.com/devvmhq/devvm/internal/seatbelt"
	"github.com/devvmhq/devvm/internal/skiptest"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/ubuntu"
	"github.com/devvmhq/devvm/internal/vmname"
)

// These tests run the real limactl on dummy instances, as Lima's own
// tests do: an instance whose image is a small local file, which can't
// boot, but which limactl creates, clones, edits, lists and deletes. They
// run in a sandbox of their own (a Lima home under /tmp, devvm's folders,
// HOME), and skip when limactl isn't on PATH. None boots a VM: those that
// start one, on macOS alone, give it a kernel that can't boot (bootless).

// realLima returns the backend on a sandbox with the real limactl, and
// the folders and files its dummy instances use.
func realLima(t *testing.T) (*Lima, fixture) {
	t.Helper()
	skiptest.NeedTool(t, "limactl")
	return dummyLima(t, sandboxDirs(t), realRunner{t})
}

// dummyLima returns the backend on d, running its commands with r, and
// the fixture it makes in d's home.
func dummyLima(t *testing.T, d paths.Dirs, r Runner) (*Lima, fixture) {
	t.Helper()
	fx := newFixture(t, d.Home)
	l := New(d, assets.FS, &msg.Fake{}, platform.Host{}, "", fetch.Net{}, nil)
	// Project VMs' disks aren't overlays here: those are qemu-img's,
	// not limactl's.
	l.Runner, l.OS = r, "darwin"
	l.Getenv = func(string) string { return "" }
	// As a test build's DEVVM_UBUNTU_URL names it, which devvm copies into
	// its own folder as it downloads Ubuntu's.
	fx.ubuntu = pinUbuntu(t, l, "file://"+fx.ubuntuDir, fx.ubuntuSum)
	img := strings.TrimPrefix(fx.ubuntu.URL, "file://")
	if err := os.MkdirAll(filepath.Dir(img), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(d.Home, "ubuntu.img"), img); err != nil {
		t.Fatal(err)
	}
	return l, fx
}

// fixture is what dummy instances use: the image (as Ubuntu's, with its
// digest), a --from conversion's files, and the folders VMs mount.
type fixture struct {
	ubuntu    ubuntu.Image // pinned, at ubuntuDir, with ubuntuSum
	ubuntuDir string
	ubuntuSum string
	converted string // disk.raw, kernel and initrd
	project   string
	agents    []string
	tools     string
	out       string // the tools build's and the conversion's output
	scripts   string // the conversion's scripts
}

// newFixture makes a fixture in dir.
func newFixture(t *testing.T, dir string) fixture {
	t.Helper()
	fx := fixture{
		converted: filepath.Join(dir, "converted"),
		project:   filepath.Join(dir, "work", "web"),
		agents:    []string{filepath.Join(dir, ".claude"), filepath.Join(dir, ".codex")},
		tools:     filepath.Join(dir, "tools"),
		out:       filepath.Join(dir, "out"),
		scripts:   filepath.Join(dir, "oci"),
	}
	for _, d := range append([]string{fx.converted, fx.project, fx.tools, fx.out, fx.scripts}, fx.agents...) {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	img := []byte("not a disk\n")
	for _, f := range []string{
		filepath.Join(dir, "ubuntu.img"), filepath.Join(fx.converted, "disk.raw"),
		filepath.Join(fx.converted, "kernel"), filepath.Join(fx.converted, "initrd"),
	} {
		if err := os.WriteFile(f, img, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	sum := sha256.Sum256(img)
	fx.ubuntuDir, fx.ubuntuSum = filepath.Join(dir, "ubuntu"), hex.EncodeToString(sum[:])
	return fx
}

// The instances the scenario makes.
const (
	dummyBase  vmname.VM = vmname.ImagePrefix + "0123456789ab"
	dummyFrom  vmname.VM = vmname.ImagePrefix + "0123456789ac"
	dummyLayer vmname.VM = vmname.ImagePrefix + "0123456789ad"
	dummySlim  vmname.VM = vmname.ImagePrefix + "0123456789ae"
	dummyVM    vmname.VM = "devvm-web-0123456789abcd"
	dummyNew   vmname.VM = "devvm-new-0123456789abce" // on dummySlim, as every new VM is
)

// step is one thing devvm does with limactl, as it does it.
type step struct {
	name string
	do   func(ctx context.Context, l *Lima) error
}

// scenario is every kind of config devvm gives an instance, step by step,
// on dummy instances: base from Ubuntu's image and from a --from
// conversion, a layer, a clone by a name Lima refuses, which makes
// nothing, the tools build VM and the conversion's VM, a slim base's
// instance and a slim VM with its ID and its disks, a legacy
// project VM with its mounts, ports, size and environment, the edits each
// start makes (a build's networks, network policy with the proxy's
// password and the VM's Want changed in the same edit, none), the project
// VM set aside under another name and put back, as a remake does, and
// everything deleted.
func scenario(fx fixture) []step {
	size := backend.Size{CPUs: 2, MemoryGiB: 3}
	sshPort := 50022
	// A start's edits, w nil for a build's VM.
	start := func(vm vmname.VM, w *backend.Want, c backend.Confinement) func(context.Context, *Lima) error {
		return func(ctx context.Context, l *Lima) error {
			in, err := l.inspect(ctx, vm)
			if err != nil {
				return err
			}
			return configure(ctx, l, in, w, c, sshPort)
		}
	}
	made := backend.Want{
		Project: fx.project, AgentDirs: fx.agents, AgentForwarding: true, Size: backend.Size{CPUs: 3, MemoryGiB: 5, DiskGiB: 120},
	}
	changed := backend.Want{Project: fx.project, AgentDirs: fx.agents[:min(1, len(fx.agents))], Size: backend.Size{CPUs: 4, MemoryGiB: 6.5, DiskGiB: 130}}
	proxy := backend.Confinement{
		Net: backend.NetProxy, ProxyPort: 3128, ProxyPassword: redact.NewSecret("pAss-0123_word"),
		Env: map[string]string{"NODE_EXTRA_CA_CERTS": "/etc/ssl/devvm.pem", "NO_PROXY": "localhost,127.0.0.1,::1"},
	}
	env := map[string]string{"LANG": "C.UTF-8"}
	return []step{
		{"base from Ubuntu's image", func(ctx context.Context, l *Lima) error {
			yaml, err := fs.ReadFile(l.Assets, originConfig)
			if err != nil {
				return err
			}
			_, err = l.createFromUbuntu(ctx, dummyBase, yaml, size)
			return err
		}},
		{"base's build start", start(dummyBase, nil, backend.Confinement{Net: backend.NetInternet})},
		{"base from a conversion", func(ctx context.Context, l *Lima) error {
			yaml, err := fs.ReadFile(l.Assets, originConfig)
			if err != nil {
				return err
			}
			return l.create(ctx, msg.M{}, dummyFrom, yaml, createArgs(dummyFrom, convertedImages(fx.converted, "root=/dev/vda rw console=hvc0", l.Arch), size))
		}},
		{"a layer", func(ctx context.Context, l *Lima) error {
			return l.Runner.Run(ctx, msg.M{}, l.limactl(ctx, layerArgs(dummyBase, dummyLayer)...))
		}},
		{"a clone by a name with dashes in a row, which Lima refuses", func(ctx context.Context, l *Lima) error {
			if l.Runner.Run(ctx, msg.M{}, l.limactl(ctx, "clone", "--tty=false", string(dummyLayer), "devvm-x--y-0123456789abcd")) == nil {
				return errors.New("made")
			}
			return nil
		}},
		{"the layer's build start", start(dummyLayer, nil, backend.Confinement{Net: backend.NetNone})},
		{"the tools build VM", func(ctx context.Context, l *Lima) error {
			mounts, err := mountsSet([]mount{{Location: fx.out, MountPoint: ptr("/mnt/devvm-tools"), Writable: ptr(true)}})
			if err != nil {
				return err
			}
			return l.Runner.Run(ctx, msg.M{}, l.limactl(ctx, toolsArgs(dummyBase, ToolsVM, mounts, backend.Size{})...))
		}},
		{"the conversion's VM", func(ctx context.Context, l *Lima) error {
			mounts, err := mountsSet([]mount{{Location: fx.out, Writable: ptr(true)}, {Location: fx.scripts, Writable: ptr(false)}})
			if err != nil {
				return err
			}
			yaml, err := fs.ReadFile(l.Assets, originConfig)
			if err != nil {
				return err
			}
			_, err = l.createFromUbuntu(ctx, OCIVM, yaml, size, "--set", mounts)
			return err
		}},
		{"a slim base", func(ctx context.Context, l *Lima) error {
			yaml, err := fs.ReadFile(l.Assets, slimConfig)
			if err != nil {
				return err
			}
			key, _ := dummySlim.ImageKey()
			return makeSlim(ctx, &l.images, dummySlim, yaml, size, backend.SlimFiles{
				Template: filepath.Join(fx.converted, "disk.raw"), Key: key, Root: key,
				Kernel: filepath.Join(fx.converted, "kernel"), Initrd: filepath.Join(fx.converted, "initrd"),
			}, new(atomic.Bool))
		}},
		{"a slim VM", func(ctx context.Context, l *Lima) error {
			return l.CreateVM(ctx, strings.TrimPrefix(string(dummySlim), vmname.ImagePrefix), backend.VMSpec{
				Name: dummyNew, Layout: state.SlimLayout, Want: made, SSHPort: sshPort + 1, Env: env,
			})
		}},
		{"a project VM", func(ctx context.Context, l *Lima) error {
			return l.CreateVM(ctx, strings.TrimPrefix(string(dummyLayer), vmname.ImagePrefix), backend.VMSpec{
				Name: dummyVM, Tools: fx.tools, ToolsAt: "/mnt/devvm-tools",
				Want: made, SSHPort: sshPort, Env: env,
			})
		}},
		{"its first start", start(dummyVM, &made, backend.Confinement{Net: backend.NetDirect, Env: env})},
		{"a start with network policy, its agents' folders, forwarding and size changed", start(dummyVM, &changed, proxy)},
		{"the same start again", start(dummyVM, &changed, proxy)},
		{"a start without network policy", start(dummyVM, &changed, backend.Confinement{Net: backend.NetDirect, Env: env})},
		{"a start with no network", start(dummyVM, &changed, backend.Confinement{Net: backend.NetNone})},
		{"the project VM set aside", func(ctx context.Context, l *Lima) error {
			aside, _ := dummyVM.Aside()
			return l.Rename(ctx, dummyVM, aside)
		}},
		{"the project VM put back", func(ctx context.Context, l *Lima) error {
			aside, _ := dummyVM.Aside()
			return l.Rename(ctx, aside, dummyVM)
		}},
		{"the build VMs deleted", func(ctx context.Context, l *Lima) error {
			if err := l.deleteIfThere(ctx, ToolsVM); err != nil {
				return err
			}
			return l.deleteIfThere(ctx, OCIVM)
		}},
		{"the project VM deleted", func(ctx context.Context, l *Lima) error { return l.Delete(ctx, dummyVM) }},
		{"the slim VM deleted", func(ctx context.Context, l *Lima) error { return l.Delete(ctx, dummyNew) }},
		{"the images deleted", func(ctx context.Context, l *Lima) error {
			for _, inst := range []vmname.VM{dummyLayer, dummyFrom, dummyBase, dummySlim} {
				key, _ := inst.ImageKey()
				if err := l.DeleteImage(ctx, key); err != nil {
					return err
				}
			}
			return nil
		}},
	}
}

// realRunner runs commands as they are, logging a failed one's output.
type realRunner struct{ t *testing.T }

func (r realRunner) Run(_ context.Context, _ msg.M, cmd *exec.Cmd) error {
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Logf("%s: %v\n%s", strings.Join(cmd.Args, " "), err, out)
	}
	return err
}

func (r realRunner) Output(cmd *exec.Cmd) ([]byte, error) {
	var errOut bytes.Buffer
	cmd.Stderr = &errOut
	out, err := cmd.Output()
	if err != nil {
		r.t.Logf("%s: %v\n%s", strings.Join(cmd.Args, " "), err, errOut.String())
	}
	return out, err
}

func (realRunner) Attach(cmd *exec.Cmd) error { return cmd.Run() }

// keptRunner is realRunner, keeping in out what the commands Run runs print.
type keptRunner struct {
	realRunner
	out *bytes.Buffer
}

func (r keptRunner) Run(_ context.Context, _ msg.M, cmd *exec.Cmd) error {
	cmd.Stdout, cmd.Stderr = r.out, r.out
	return cmd.Run()
}

// bootless is the backend on a sandbox with the real limactl and a new
// dummy instance, dummyBase, of a 64 MiB disk that the driver takes and a
// kernel that it can't boot. startLog starts it.
func bootless(t *testing.T) *Lima {
	t.Helper()
	l, fx := realLima(t)
	raw := filepath.Join(l.Dirs.Home, "raw.img")
	if err := errors.Join(os.WriteFile(raw, nil, 0o600), os.Truncate(raw, 64<<20)); err != nil {
		t.Fatal(err)
	}
	yaml := "vmType: vz\nimages: [{location: " + raw + ", arch: " + limaArch(l.Arch) +
		", kernel: {location: " + filepath.Join(fx.converted, "kernel") + ", cmdline: x}}]\n" +
		"disk: 64MiB\nmemory: 512MiB\ncpus: 1\nmounts: []\nmountType: virtiofs\ncontainerd: {system: false, user: false}\n"
	cmd := l.limactl(t.Context(), "create", "--tty=false", "--name="+dummyBase.String(), "-")
	cmd.Stdin = strings.NewReader(yaml)
	if err := l.Runner.Run(t.Context(), msg.M{}, cmd); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context()) // it has ended by now
		_ = l.Runner.Run(ctx, msg.M{}, l.limactl(ctx, "delete", "-f", dummyBase.String()))
	})
	return l
}

// startLog starts bootless's instance confined, with no network, which
// must fail at the driver, once it's given the kernel, and returns what
// limactl start and the VM's hostagent said.
func startLog(t *testing.T, l *Lima) string {
	t.Helper()
	var out bytes.Buffer
	l.Runner = keptRunner{realRunner{t}, &out}
	defer func() { l.Runner = realRunner{t} }()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	if err := l.start(ctx, dummyBase, nil, backend.Confinement{Net: backend.NetNone}); err == nil || ctx.Err() != nil {
		t.Errorf("a kernel that can't boot started, or its start hung: %v", err)
	}
	// None when the start failed before it ran its hostagent.
	ha, _ := os.ReadFile(filepath.Join(l.Dirs.LimaVM(dummyBase), "ha.stderr.log"))
	log := out.String() + string(ha)
	if !strings.Contains(log, "VZErrorDomain") {
		t.Errorf("the start failed before the driver had the kernel:\n%s", log)
	}
	return log
}

// The first start in an empty Lima home gets past devvm's sandbox on
// macOS, to the kernel, which this one can't boot, though the sandbox
// lets no start write Lima's _config, where a home's first start makes
// networks.yaml.
func TestFirstStartConfined(t *testing.T) {
	if runtime.GOOS != "darwin" {
		skiptest.Skip(t, skiptest.NotOS("darwin"), "a start confined as on macOS needs macOS's sandbox-exec")
	}
	l := bootless(t)
	networks := filepath.Join(l.Dirs.Lima, "_config", "networks.yaml")
	if _, err := os.Stat(networks); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("limactl create made networks.yaml: %v", err)
	}
	startLog(t, l)
	if _, err := os.Stat(networks); err != nil {
		t.Error(err)
	}
}

// A confined start with a qemu-img and an ssh of your own first on PATH,
// and named by SSH, runs neither, as the sandbox lets no program of yours
// read its own files: Lima grows the main disk and reads the extra one
// itself, and runs macOS's ssh.
func TestConfinedStartRunsMacOSPrograms(t *testing.T) {
	if runtime.GOOS != "darwin" {
		skiptest.Skip(t, skiptest.NotOS("darwin"), "a start confined as on macOS needs macOS's sandbox-exec")
	}
	l := bootless(t)
	if err := networksFile(t.Context(), l); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"disk", "import", "--tty=false", "devvm-extra", filepath.Join(l.Dirs.Home, "raw.img")},
		{"edit", "--tty=false", dummyBase.String(), "--disk=1", "--set", `.additionalDisks = [{"name":"devvm-extra","format":false}]`},
	} {
		if err := l.Runner.Run(t.Context(), msg.M{}, l.limactl(t.Context(), args...)); err != nil {
			t.Fatal(err)
		}
	}
	mine := filepath.Join(l.Dirs.Home, "mine")
	if err := os.Mkdir(mine, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"qemu-img", "ssh"} {
		if err := exectest.WriteFile(filepath.Join(mine, name), []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", mine+":"+os.Getenv("PATH"))
	t.Setenv("SSH", filepath.Join(mine, "ssh"))
	if log := startLog(t, l); strings.Contains(log, mine) {
		t.Errorf("Lima ran a program of yours:\n%s", log)
	}
	if fi, err := os.Stat(filepath.Join(l.Dirs.LimaVM(dummyBase), "disk")); err != nil || fi.Size() != 1<<30 {
		t.Errorf("the main disk didn't grow to 1 GiB: %v, %v", fi, err)
	}
}

// Under the real sandbox, a program called qemu-img, and a link to one,
// can't be looked up, while other programs, a folder of that name and what
// is in it, and a file of that name in a folder the VM mounts can.
func TestProfileHidesQEMU(t *testing.T) {
	if runtime.GOOS != "darwin" {
		skiptest.Skip(t, skiptest.NotOS("darwin"), "it runs macOS's sandbox-exec")
	}
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	at := func(p string) string { return filepath.Join(tmp, p) }
	for _, f := range []string{"cellar/qemu-img", "cellar/other", "qemu-img/proj/file", "rw/qemu-img", "ro/qemu-img", "lima/vm/x", "t/x"} {
		if err := errors.Join(os.MkdirAll(filepath.Dir(at(f)), 0o700), os.WriteFile(at(f), nil, 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(os.Mkdir(at("bin"), 0o700), os.Symlink("../cellar/qemu-img", at("bin/qemu-img")), os.Symlink("../cellar/other", at("bin/other"))); err != nil {
		t.Fatal(err)
	}
	p, err := newProfile(sandboxFiles{
		LimaHome: at("lima"), LimaDir: at("lima/vm"), Temp: at("t"),
		Mounts: []mount{{Location: at("qemu-img/proj"), Writable: ptr(true)}, {Location: at("rw"), Writable: ptr(true)}, {Location: at("ro")}},
	})
	if err != nil {
		t.Fatal(err)
	}
	p.SSHPort = 2222
	for f, seen := range map[string]bool{
		"cellar/qemu-img": false, "bin/qemu-img": false,
		"cellar/other": true, "bin/other": true, "qemu-img": true, "qemu-img/proj/file": true, "rw/qemu-img": true, "ro/qemu-img": true,
	} {
		out, err := exec.CommandContext(t.Context(), seatbelt.Exec, "-p", p.render(), "/usr/bin/stat", "-L", at(f)).CombinedOutput() //nolint:gosec // the test's own profile and files
		if (err == nil) != seen {
			t.Errorf("%s can be looked up: %v, want %v: %s", f, err == nil, seen, out)
		}
	}
}

// validate runs limactl validate on the Lima config of each instance in
// l's Lima home, and returns those it found.
func validate(t *testing.T, l *Lima) []vmname.VM {
	t.Helper()
	ins, err := l.list(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var names []vmname.VM
	for _, in := range ins {
		names = append(names, in.Name)
		yaml := filepath.Join(l.Dirs.LimaVM(in.Name), "lima.yaml")
		if err := l.Runner.Run(t.Context(), msg.M{}, l.limactl(t.Context(), "validate", yaml)); err != nil {
			data, _ := os.ReadFile(yaml) //nolint:gosec // the test's own instance
			t.Errorf("%s isn't valid: %v\n%s", in.Name, err, data)
		}
	}
	return names
}

// Every Lima config devvm makes passes limactl validate, step by step:
// what limactl create, clone and edit write, and the proxy's password
// devvm writes into lima.yaml itself.
func TestLimaConfigsValid(t *testing.T) {
	l, fx := realLima(t)
	for _, s := range scenario(fx) {
		if err := s.do(t.Context(), l); err != nil {
			t.Fatalf("%s: %v", s.name, err)
		}
		names := validate(t, l)
		t.Logf("%s: %s valid", s.name, vmname.Join(names, ", "))
		if strings.HasPrefix(s.name, "a start with network policy") {
			data, err := os.ReadFile(filepath.Join(l.Dirs.LimaVM(dummyVM), "lima.yaml"))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Contains(data, []byte(":pAss-0123_word@")) || bytes.Contains(data, []byte(passwordStandIn)) {
				t.Errorf("the proxy's password isn't filled in:\n%s", data)
			}
		}
	}
	if names := validate(t, l); len(names) > 0 {
		t.Errorf("left behind: %q", names)
	}
	// limactl validate reads what it checks.
	bad := filepath.Join(l.Dirs.Home, "bad.yaml")
	if err := os.WriteFile(bad, []byte("cpus: many\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := l.Runner.Run(t.Context(), msg.M{}, l.limactl(t.Context(), "validate", bad)); err == nil {
		t.Error("limactl validate passed a config with cpus: many")
	}
}
