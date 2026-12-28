package lima

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/fstest"
	"time"

	"github.com/devvmhq/devvm/assets"
	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/daemon"
	"github.com/devvmhq/devvm/internal/exectest"
	"github.com/devvmhq/devvm/internal/fetch"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/platform"
	"github.com/devvmhq/devvm/internal/safefile"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/stubtest"
	"github.com/devvmhq/devvm/internal/ubuntu"
	"github.com/devvmhq/devvm/internal/vmname"
)

// call is a command the fake runner was given.
type call struct {
	argv  []string // the program's base name, then its arguments
	env   []string
	dir   string
	stdin string // what a script fed on its input got
	// stdout and stderr are the command's own, as given.
	stdout, stderr io.Writer
	// signalsOnly is whether it ran under sandbox-exec's signalsOnly
	// profile, an open start's on macOS, which argv leaves out.
	signalsOnly bool
}

func (c call) line() string { return strings.Join(c.argv, " ") }

// unwrapped is cmd's arguments without sandbox-exec's signalsOnly
// profile, an open start's on macOS, before them.
func unwrapped(cmd *exec.Cmd) []string {
	if a := cmd.Args; len(a) > 3 && filepath.Base(a[0]) == "sandbox-exec" && a[1] == "-p" && a[2] == signalsOnly {
		return a[3:]
	}
	return cmd.Args
}

// fakeRunner runs nothing: it records each command and answers Output from
// out, by command line ("limactl list --json"). Commands whose line starts
// with a key of fail fail.
type fakeRunner struct {
	mu    sync.Mutex
	calls []call
	out   map[string]string
	fail  []string
	do    func(c call) // run for each command
	// stdout is what a command that starts with a key writes to its
	// output, and exit the code one that starts with a key exits with.
	stdout map[string]string
	exit   map[string]int
	// profile is what the VM's ~/.profile prints before each command in
	// the VM.
	profile string
	// labelled counts the commands Run was given with a step, which a
	// phase's count numbers, and steps is each one's step, by its
	// command line.
	labelled int
	steps    map[string]string
	// t, when set, fails a command that changes an instance without its
	// lock, and any other that has it (writesInstance).
	t *testing.T
}

// writesInstance reports whether a command makes, changes or deletes an
// instance's folder, so it holds the instance's lock (instanceLock).
// limactl start doesn't: its hostagent, which runs on, would keep it.
func writesInstance(argv []string) bool {
	switch argv[0] {
	case "limactl":
		return slices.Contains([]string{"clone", "create", "edit", "delete"}, argv[1])
	case "qemu-img":
		return argv[1] == "create" && filepath.Base(argv[len(argv)-1]) == "disk"
	}
	return false
}

// cutMark splits the mark that inGuest has a script print first from the
// script.
func cutMark(script string) (mark, rest string, ok bool) {
	after, ok := strings.CutPrefix(script, "echo "+markPrefix)
	if !ok {
		return "", script, false
	}
	mark, rest, ok = strings.Cut(after, " && ")
	return markPrefix + mark, rest, ok
}

func (f *fakeRunner) record(cmd *exec.Cmd) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	argv := append([]string{filepath.Base(cmd.Path)}, cmd.Args[1:]...)
	signalsOnly := len(argv) > 3 && argv[0] == "sandbox-exec" && argv[1] == "-p" && argv[2] == signalsOnly
	if signalsOnly {
		argv = append([]string{filepath.Base(argv[3])}, argv[4:]...)
	}
	// limactl stop holds the VM's pid lock on macOS alone (vmPIDs.lock).
	stop := argv[0] == "limactl" && len(argv) > 1 && argv[1] == "stop"
	if has := len(cmd.ExtraFiles) > 0; f.t != nil && !stop && has != writesInstance(argv) {
		f.t.Errorf("%q has an instance's lock: %v", argv, has)
	}
	// A command whose output devvm reads prints its mark first, which the
	// recorded line leaves out, as it's another each time (inGuest).
	if len(argv) > 1 && argv[1] == "shell" && cmd.Stdout != nil {
		_, _ = io.WriteString(cmd.Stdout, f.profile)
	}
	if mark, rest, ok := cutMark(argv[len(argv)-1]); ok {
		argv[len(argv)-1] = rest
		_, _ = io.WriteString(cmd.Stdout, mark+"\n")
	}
	c := call{argv: argv, env: cmd.Env, dir: cmd.Dir, stdout: cmd.Stdout, stderr: cmd.Stderr, signalsOnly: signalsOnly}
	if cmd.Stdin != nil {
		b, _ := io.ReadAll(cmd.Stdin)
		c.stdin = string(b)
	}
	f.calls = append(f.calls, c)
	if f.do != nil {
		f.do(c)
	}
	for p, out := range f.stdout {
		if strings.HasPrefix(c.line(), p) && cmd.Stdout != nil {
			_, _ = io.WriteString(cmd.Stdout, out)
		}
	}
	for p, code := range f.exit {
		if strings.HasPrefix(c.line(), p) {
			return exec.Command("sh", "-c", "exit "+strconv.Itoa(code)).Run() //nolint:gosec,noctx // an exit code the test sets, from a shell that ends at once
		}
	}
	for _, p := range f.fail {
		if strings.HasPrefix(c.line(), p) {
			return errors.New("failed")
		}
	}
	return nil
}

func (f *fakeRunner) Run(_ context.Context, step msg.M, cmd *exec.Cmd) error {
	if step.ID() != "" {
		f.mu.Lock()
		f.labelled++
		if f.steps == nil {
			f.steps = map[string]string{}
		}
		f.steps[strings.Join(unwrapped(cmd), " ")] = msg.NamesOf(step)
		f.mu.Unlock()
	}
	return f.record(cmd)
}

func (f *fakeRunner) Output(cmd *exec.Cmd) ([]byte, error) {
	if err := f.record(cmd); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return []byte(f.out[f.calls[len(f.calls)-1].line()]), nil
}

func (f *fakeRunner) Attach(cmd *exec.Cmd) error { return f.record(cmd) }

// lines returns the calls' command lines, without the read-only ones
// (list, --version, info, qemu-img info).
func (f *fakeRunner) lines() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var ls []string
	for _, c := range f.calls {
		if l := c.line(); !strings.HasPrefix(l, "limactl list") && !strings.HasPrefix(l, "qemu-img info") && l != "limactl --version" && l != "limactl info" {
			ls = append(ls, l)
		}
	}
	return ls
}

// sandbox points devvm's folders into a new folder under /tmp (short, for
// Lima's socket paths), with the stubs first on PATH.
func sandbox(t *testing.T) (paths.Dirs, *stubtest.Stubs) {
	t.Helper()
	stubs := stubtest.New(t)
	return sandboxDirs(t), stubs
}

// sandboxDirs is sandbox without the stubs: HOME, devvm's folders and its
// Lima home in a new folder under /tmp.
func sandboxDirs(t *testing.T) paths.Dirs {
	t.Helper()
	root, err := os.MkdirTemp("/tmp", "dvl.")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"home", "data", "config"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	t.Setenv("DEVVM_LIMA_HOME", filepath.Join(root, "lima"))
	t.Setenv("LIMA_HOME", "/elsewhere") // never devvm's
	d, err := paths.FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// testLima returns the backend on a sandbox, as on host os, with the fake
// runner; warnings go to warned.
func testLima(t *testing.T, goos string) (*Lima, *fakeRunner, *msg.Recorder) {
	t.Helper()
	l, f, warned, _ := limaOn(t, goos)
	return l, f, warned
}

// limaOn is testLima, with the sandbox's stubs.
func limaOn(t *testing.T, goos string) (*Lima, *fakeRunner, *msg.Recorder, *stubtest.Stubs) {
	t.Helper()
	d, stubs := sandbox(t)
	l := New(d, assets.FS, &msg.Fake{}, platform.Host{}, "", fetch.Net{}, nil)
	f := &fakeRunner{t: t, out: map[string]string{"limactl info": `{"sharePaths":["/opt/lima/share/lima"],"libexecPaths":["/opt/lima/libexec/lima"]}`}}
	warned := &msg.Recorder{}
	l.Runner, l.OS, l.Arch, l.Self = f, goos, "arm64", "/opt/my devvm/devvm"
	// The stub limactl's state, which it reads and writes under
	// sandbox-exec.
	l.SandboxOpen = []string{stubs.Dir}
	// No process is a VM's hostagent here, unless a test says so of this
	// one, the one process listed.
	l.Processes = func() ([]int, error) { return []int{os.Getpid()}, nil }
	l.ProcessArgs = func(int) ([]string, error) { return nil, errors.New("no hostagent here") }
	l.ProcessStart = func(pid int) (string, error) { return strconv.Itoa(pid) + ".000000", nil }
	l.ProcessParent = func(int) (int, error) { return 1, nil }
	l.Signal = func(int, syscall.Signal) error { return errors.New("no signal here") }
	l.Getenv = func(string) string { return "" }
	l.Spawn = func(daemon.Cmd) (*daemon.Handle, error) { return nil, errors.New("no build proxy here") }
	l.Tick = time.Millisecond
	l.MacOS = func() string { return "26.0" }
	l.KVM = filepath.Join(t.TempDir(), "kvm")
	if err := os.WriteFile(l.KVM, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	l.Reporter = &msg.Fake{OnWarn: warned.Add}
	forms(l, goos == "darwin")
	l.Ubuntu = &testFinder{}
	// The pinned image as if devvm had downloaded it (cloudimage_test.go
	// tests the download).
	l.LocalImage = func(_ context.Context, img ubuntu.Image) (string, error) {
		return l.Dirs.UbuntuImage(strings.TrimPrefix(img.Digest, "sha256:")), nil
	}
	pinUbuntu(t, l, testUbuntuURL, testUbuntuSum)
	return l, f, warned, stubs
}

// testFinder stands in for ubuntu.Finder: releases, newest last, each with
// an image for every architecture, or err; it records what it's asked.
type testFinder struct {
	releases []string // none: release-20260101 alone
	err      error
	asked    []string // "newest <before>" or "release <name>"
}

func (f *testFinder) pin(rel string) state.UbuntuPin {
	return state.UbuntuPin{Release: rel, File: ubuntu.File("arm64"), Digest: "sha256:" + strings.Repeat("e", 64), Pinned: time.Now().UTC()}
}

func (f *testFinder) Newest(_ context.Context, before string) (state.UbuntuPin, error) {
	f.asked = append(f.asked, "newest "+before)
	if f.err != nil {
		return state.UbuntuPin{}, f.err
	}
	rels := f.releases
	if rels == nil {
		rels = []string{"release-20260101"}
	}
	for i := len(rels) - 1; i >= 0; i-- {
		if before == "" || rels[i] < before {
			return f.pin(rels[i]), nil
		}
	}
	return state.UbuntuPin{}, msg.NoUbuntuRelease("x", ubuntu.Version)
}

func (f *testFinder) Release(_ context.Context, rel string) (state.UbuntuPin, error) {
	f.asked = append(f.asked, "release "+rel)
	if f.err != nil {
		return state.UbuntuPin{}, f.err
	}
	return f.pin(rel), nil
}

// The cloud image test Limas have pinned, at a URL nothing answers, and
// its SHA-256.
const (
	testUbuntuURL = "https://example.com/r"
	testUbuntuSum = "1111111111111111111111111111111111111111111111111111111111111111"
)

// pinUbuntu pins a cloud image for l's architecture, at url, with sum as
// its SHA-256, and returns it.
func pinUbuntu(t *testing.T, l *Lima, url, sum string) ubuntu.Image {
	t.Helper()
	l.UbuntuURL = url
	p := state.UbuntuPin{Release: "release-20260101", File: ubuntu.File(l.Arch), Digest: "sha256:" + sum, Pinned: time.Now().UTC()}
	if err := state.WriteUbuntuPin(l.Dirs, p); err != nil {
		t.Fatal(err)
	}
	return ubuntu.ImageOf(url, p)
}

// forms has l's file system make clones of files, as APFS and XFS do, or
// none, as ext4 does, whatever the test's own makes: a clone is a copy
// here.
func forms(l *Lima, clones bool) {
	l.Reflink = func(src, dst string, perm os.FileMode) error {
		if !clones {
			return errors.ErrUnsupported
		}
		return platform.CloneFile(src, dst, perm)
	}
	l.StatFolder = func(string) (platform.FolderStat, error) {
		return platform.FolderStat{Clones: clones, Mount: "/Volumes/data"}, nil
	}
}

// stubLima is testLima with the real runner, so limactl is the stub.
func stubLima(t *testing.T) (*Lima, *msg.Recorder, *stubtest.Stubs) {
	t.Helper()
	l, _, warned, stubs := limaOn(t, "darwin")
	l.Runner = stubtest.ExecRunner{}
	return l, warned, stubs
}

// An image's instance is devvm-img-<key>; a project VM's from a folder
// named img-… isn't one, so gc never takes it for an image.
func TestImageKey(t *testing.T) {
	for _, c := range []struct {
		name vmname.VM
		key  string
		ok   bool
	}{
		{"devvm-img-0123456789ab", "0123456789ab", true},
		{"devvm-img-x", "x", true},
		{"devvm-img-keep-0123456789abcd", "keep-0123456789abcd", false},
		{"devvm-img-", "", false},
		{"devvm-web-0123456789abcd", "", false},
		{"other", "", false},
	} {
		if key, ok := c.name.ImageKey(); ok != c.ok || ok && key != c.key {
			t.Errorf("ImageKey(%q) = %q, %v", c.name, key, ok)
		}
	}
}

// Lima runs on devvm's own Lima home (DEVVM_LIMA_HOME, never LIMA_HOME),
// from devvm's data folder, never the caller's: Lima writes
// lima.REJECTED.yaml into the folder it runs in.
// On Linux hosts an image's and a tools build's disks start as full
// copies of their parent's, so those floors are higher; a VM's is an
// overlay, so its floor is the same.
func TestFloors(t *testing.T) {
	mac, _, _ := testLima(t, "darwin")
	linux, _, _ := testLima(t, "linux")
	m, l := mac.Floors(), linux.Floors()
	if l.Image <= m.Image || l.Tools <= m.Tools || l.VM != m.VM || l.Base != m.Base || l.PerTool != m.PerTool {
		t.Errorf("macOS %+v, Linux %+v", m, l)
	}
}

func TestLimactlUsesDevvmsHomeAndFolder(t *testing.T) {
	l, _, stubs := stubLima(t)
	t.Chdir(t.TempDir())
	if _, err := l.List(t.Context()); err != nil {
		t.Fatal(err)
	}
	want := "cwd=" + l.Dirs.Data + " LIMA_HOME=" + os.Getenv("DEVVM_LIMA_HOME") + "\n"
	if got := stubs.Read(t, "limactl-env"); got != want {
		t.Errorf("limactl ran with %q, want %q", got, want)
	}
}

func TestSetEnv(t *testing.T) {
	got := setEnv([]string{"A=1", "B=2", "AB=3"}, "A=9", "B", "C=x=y")
	if want := []string{"AB=3", "A=9", "C=x=y"}; !slices.Equal(got, want) {
		t.Errorf("setEnv = %q, want %q", got, want)
	}
}

// Lima's global configs in devvm's Lima home would reach every VM, and a
// network devvm didn't give a VM would reach around its proxy: no start.
func TestStartRefusesGlobalConfigsAndNetworks(t *testing.T) {
	l, f, _ := testLima(t, "darwin")
	f.out["limactl list --json"] = `{"name":"devvm-img-x","status":"Stopped","config":{"networks":[{"vzNAT":true}]}}`
	cfg := filepath.Join(l.Dirs.Lima, "_config")
	if err := os.MkdirAll(cfg, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg, "default.yaml"), []byte("networks: [{vzNAT: true}]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := l.start(t.Context(), "devvm-img-x", nil, backend.Confinement{Net: backend.NetInternet})
	if msg.IDOf(err) != "lima_global_config" || !strings.Contains(msg.NamesOf(err), "files="+filepath.Join(cfg, "default.yaml")) {
		t.Errorf("with default.yaml: %v", err)
	}
	f.out["limactl --version"] = "limactl version 2.3.0\n"
	if err := backend.Check(t.Context(), l); msg.IDOf(err) != "lima_global_config" {
		t.Errorf("Check with default.yaml: %v", err)
	}
	if err := os.Remove(filepath.Join(cfg, "default.yaml")); err != nil {
		t.Fatal(err)
	}
	err = l.start(t.Context(), "devvm-img-x", nil, backend.Confinement{Net: backend.NetInternet})
	if want := "vm_has_networks file=" + filepath.Join(l.Dirs.Lima, "devvm-img-x", "lima.yaml") + " vm=devvm-img-x"; err == nil || msg.NamesOf(err) != want {
		t.Errorf("with a network: %v, want %s", err, want)
	}
	if got := f.lines(); len(got) > 0 {
		t.Errorf("ran %q", got)
	}
}

// Lima keeps a VM's ssh socket in its folder, OpenSSH adds 17 characters
// while making it, and Lima refuses a socket path of paths.SocketMax
// characters or more: the name gets what's left.
func TestNameMax(t *testing.T) {
	l, f, _ := testLima(t, "darwin")
	n := l.NameMax()
	if sock := len(l.Dirs.Lima) + 1 + n + len("/ssh.sock") + 17; sock != paths.SocketMax-1 {
		t.Errorf("NameMax %d gives a socket path of %d characters for a Lima home of %d", n, sock, len(l.Dirs.Lima))
	}
	long := vmname.VM("devvm-" + strings.Repeat("x", n) + "-0123456789abcd")
	err := l.CreateVM(t.Context(), "k", backend.VMSpec{Name: long})
	if msg.IDOf(err) != "lima_home_too_long" {
		t.Errorf("a name too long: %v", err)
	}
	if len(f.calls) > 0 {
		t.Errorf("ran %q", f.lines())
	}
	l.Dirs.Lima = "/" + strings.Repeat("x", 80)
	if l.NameMax() != 0 {
		t.Errorf("NameMax for a long home: %d", l.NameMax())
	}
}

// Everything is native but ports, which devvm's forwarder forwards: an
// emulation, reviewed; read-only paths, which only a Linux host whose
// probe passes has; and the mount cache, which only a Linux host's 9p
// has.
func TestCaps(t *testing.T) {
	l, _, _ := testLima(t, "darwin")
	if err := l.Caps().Check(); err != nil {
		t.Error(err)
	}
	for _, f := range backend.Features {
		c := l.Caps()[f]
		if f == backend.FeatureReadOnlyPaths || f == backend.FeatureMountCache {
			continue
		}
		if f == backend.FeaturePorts || f == backend.FeaturePortsAll {
			if c != backend.Emulated(true) {
				t.Errorf("%s: %+v, want emulated and reviewed", f, c)
			}
		} else if !c.IsNative() {
			t.Errorf("%s isn't native", f)
		}
	}
	for _, tc := range []struct {
		os    string
		probe error
		want  backend.Support
	}{
		{"darwin", nil, backend.None},
		{"linux", nil, backend.Native},
		{"linux", errors.New("no"), backend.None},
	} {
		l, _, _ := testLima(t, tc.os)
		l.Pins = func() error { return tc.probe }
		if got := l.Caps()[backend.FeatureReadOnlyPaths]; got != tc.want {
			t.Errorf("%s, probe %v: read-only-paths %s", tc.os, tc.probe, got)
		}
		if got, want := l.Caps()[backend.FeatureMountCache], tc.os == "linux"; got.IsNative() != want {
			t.Errorf("%s: mount-cache %s", tc.os, got)
		}
		if err := l.Caps().Check(); err != nil {
			t.Errorf("%s: %v", tc.os, err)
		}
	}
	// The probe runs devvm's own binary, which a test binary isn't.
	n := New(paths.Dirs{}, assets.FS, &msg.Fake{}, platform.Host{}, "", fetch.Net{}, nil)
	n.Self = "/x/lima.test"
	if err := n.Pins(); !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("a test binary probed: %v", err)
	}
}

// stepNames are steps' names, in order.
func stepNames(steps []image.Step) []string {
	names := make([]string, len(steps))
	for i, s := range steps {
		names[i] = s.Name
	}
	return names
}

// Base's origin is the Ubuntu cloud image pinned on this machine, for the
// host ("" before one is, or when the one pinned is another
// architecture's), base's disk and base.yaml; with --from, the conversion's scripts in
// between, build.sh as root with the user it makes the image's, and none
// of oci/'s other files. Without the user, or devvm's files, there's
// none.
func TestOrigin(t *testing.T) {
	l, _, _ := testLima(t, "darwin")
	l.User = func() (*user.User, error) { return &user.User{Username: "me", Uid: "501"}, nil }
	f := &backend.From{Ref: "debian:12", Digest: "debian@sha256:aaaa"}
	want := "release-20260101 ubuntu-26.04-server-cloudimg-arm64.img sha256:" + testUbuntuSum
	for arch, pin := range map[string]string{"arm64": want, "amd64": ""} {
		l.Arch = arch
		steps, err := l.Origin(nil, state.LegacyLayout)
		if err != nil || !slices.Equal(stepNames(steps), []string{originUbuntu, originDisk, originConfig}) ||
			!slices.Equal(steps[0].Args, []string{pin}) || !slices.Equal(steps[1].Args, []string{"20"}) {
			t.Fatalf("%s: Origin = %q, %v", arch, stepNames(steps), err)
		}
		if yaml, _ := fs.ReadFile(assets.FS, "base.yaml"); !bytes.Equal(steps[2].Data, yaml) {
			t.Errorf("%s: base.yaml isn't devvm's", arch)
		}
	}
	l.Arch = "arm64"
	if err := os.Remove(l.Dirs.UbuntuPin()); err != nil {
		t.Fatal(err)
	}
	if steps, err := l.Origin(nil, state.LegacyLayout); err != nil || steps[0].Args[0] != "" {
		t.Errorf("nothing pinned: %+v, %v", steps, err)
	}
	if err := os.WriteFile(l.Dirs.UbuntuPin(), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Origin(nil, state.LegacyLayout); err == nil {
		t.Error("a broken pin: no error")
	}
	pinUbuntu(t, l, testUbuntuURL, testUbuntuSum)
	steps, err := l.Origin(f, state.LegacyLayout)
	if want := slices.Concat([]string{originUbuntu}, conversionScripts, []string{originDisk, originConfig}); err != nil || !slices.Equal(stepNames(steps), want) {
		t.Fatalf("Origin(--from) = %q, %v; want %q", stepNames(steps), err, want)
	}
	build := steps[1]
	if want := []string{f.Digest, f.Ref, "me", "501", "/home/me.guest", convertedSize}; !build.Root || !slices.Equal(build.Args, want) || len(want) != convertArgs {
		t.Errorf("build.sh: root %v, %q; want %q", build.Root, build.Args, want)
	}
	// A --from base's disk is its converted disk's, 20 GiB, as a legacy
	// base's is; a slim base's recipe keeps naming 100 GiB, which only its
	// key and the kernel bundle's hash.
	for _, c := range []struct {
		f      *backend.From
		layout state.ImageLayout
		want   string
	}{{f, state.LegacyLayout, "20"}, {nil, state.LegacyLayout, "20"}, {nil, state.SlimLayout, "100"}} {
		steps, err := l.Origin(c.f, c.layout)
		if err != nil {
			t.Fatal(err)
		}
		i := slices.Index(stepNames(steps), originDisk)
		if i < 0 || !slices.Equal(steps[i].Args, []string{c.want}) {
			t.Errorf("Origin(%v, %s)'s disk: %+v, want %s", c.f != nil, c.layout, steps, c.want)
		}
	}
	if convertedSize != gibString(backend.ImageDiskGiB)+"G" {
		t.Errorf("the converted disk is %s, base's disk %d GiB", convertedSize, backend.ImageDiskGiB)
	}
	if _, err := l.originOf(steps, f, false); err != nil {
		t.Errorf("originOf(Origin(f)) = %v", err)
	}
	l.User = func() (*user.User, error) { return nil, errors.New("no user") }
	if _, err := l.Origin(f, state.LegacyLayout); err == nil {
		t.Error("Origin without a user: no error")
	}
	if _, err := l.Origin(nil, state.LegacyLayout); err != nil {
		t.Errorf("Ubuntu's base needs no user: %v", err)
	}
	for _, own := range []fstest.MapFS{{}, {"base.yaml": {Data: []byte("x")}}} {
		l.Assets = own
		if _, err := l.Origin(f, state.LegacyLayout); err == nil {
			t.Errorf("Origin without devvm's files %v: no error", slices.Collect(maps.Keys(own)))
		}
	}
}

// BuildImage runs only the origin it's given, and refuses one Origin
// wouldn't make: another Ubuntu, no base.yaml, a conversion that isn't
// what --from asks for or names other files.
func TestOriginOfRefuses(t *testing.T) {
	l, _, _ := testLima(t, "darwin")
	l.User = func() (*user.User, error) { return &user.User{Username: "me", Uid: "501"}, nil }
	f := &backend.From{Ref: "debian:12", Digest: "debian@sha256:aaaa"}
	good, err := l.Origin(f, state.LegacyLayout)
	if err != nil {
		t.Fatal(err)
	}
	ubuntuOnly, err := l.Origin(nil, state.LegacyLayout)
	if err != nil {
		t.Fatal(err)
	}
	change := func(fn func(steps []image.Step) []image.Step) []image.Step {
		steps := slices.Clone(good)
		steps[1].Args = slices.Clone(steps[1].Args)
		return fn(steps)
	}
	disk := func(size string) []image.Step {
		return change(func(s []image.Step) []image.Step {
			s[len(s)-2] = image.Step{Name: originDisk, Args: []string{size}}
			return s
		})
	}
	for name, c := range map[string]struct {
		steps []image.Step
		from  *backend.From
	}{
		"another Ubuntu": {change(func(s []image.Step) []image.Step { s[0].Args = []string{"x"}; return s }), f},
		"no base.yaml":   {change(func(s []image.Step) []image.Step { return s[:len(s)-1] }), f},
		"no disk": {change(func(s []image.Step) []image.Step {
			return slices.DeleteFunc(s, func(st image.Step) bool { return st.Name == originDisk })
		}), f},
		"a disk that isn't a size": {change(func(s []image.Step) []image.Step {
			s[len(s)-2] = image.Step{Name: originDisk, Args: []string{"big"}}
			return s
		}), f},
		// Sizes ParseFloat reads without an error, or as infinity: never a disk.
		"a disk of NaN":             {disk("NaN"), f},
		"a disk of Inf":             {disk("Inf"), f},
		"a disk past floats":        {disk("1e400"), f},
		"a conversion without one":  {good, nil},
		"no conversion with --from": {ubuntuOnly, f},
		"another digest":            {change(func(s []image.Step) []image.Step { s[1].Args[0] = "debian@sha256:bbbb"; return s }), f},
		"a script of its own":       {change(func(s []image.Step) []image.Step { s[2].Name = "oci/../../x"; return s }), f},
		"another script's arguments": {change(func(s []image.Step) []image.Step {
			s[1].Args = s[1].Args[:2]
			return s
		}), f},
	} {
		if _, err := l.originOf(c.steps, c.from, false); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

const listed = `{"name":"devvm-img-0123456789ab","status":"Stopped","cpus":4,"memory":8589934592,"disk":107374182400}
{"name":"devvm-img-x-0123456789abcd","status":"Running","cpus":2,"memory":4294967296,"disk":107374182400,"config":{"mounts":[{"location":"/p","writable":true},{"location":"/h/.claude","mountPoint":"/h/.claude","writable":false},{"location":"/d/tools","mountPoint":"/mnt/devvm-tools","writable":false}],"ssh":{"forwardAgent":true}}}
{"name":"devvm-tools-build","status":"Stopped"}
`

// Images are devvm-img-<key>; a project VM for a folder named img-… is
// still a project VM.
func TestListAndImages(t *testing.T) {
	l, f, _ := testLima(t, "darwin")
	f.out["limactl list --json"] = listed
	keys, err := l.Images(t.Context())
	if err != nil || !slices.Equal(keys, []string{"0123456789ab"}) {
		t.Errorf("Images: %q, %v", keys, err)
	}
	ins, err := l.List(t.Context())
	if err != nil || len(ins) != 2 || ins[0].Name != "devvm-img-x-0123456789abcd" || ins[1].Name != "devvm-tools-build" {
		t.Fatalf("List: %+v, %v", ins, err)
	}
	want := backend.Instance{
		Name: "devvm-img-x-0123456789abcd", Status: backend.StatusRunning,
		Size:      backend.Size{CPUs: 2, MemoryGiB: 4, DiskGiB: 100},
		AgentDirs: []string{"/h/.claude"}, AgentForwarding: true,
	}
	if got := ins[0]; got.Name != want.Name || got.Status != want.Status || got.Size != want.Size ||
		!slices.Equal(got.AgentDirs, want.AgentDirs) || got.AgentForwarding != want.AgentForwarding {
		t.Errorf("Inspect: %+v, want %+v", got, want)
	}
	if _, err := l.Inspect(t.Context(), "nope"); !errors.Is(err, backend.ErrNotFound) {
		t.Errorf("Inspect nope: %v", err)
	}
	if err := l.Stop(t.Context(), "nope"); !errors.Is(err, backend.ErrNotFound) {
		t.Errorf("Stop nope: %v", err)
	}
}

func TestDeleteImage(t *testing.T) {
	l, f, _ := testLima(t, "darwin")
	f.out["limactl list --json"] = listed
	if err := l.DeleteImage(t.Context(), "x-0123456789abcd"); msg.IDOf(err) != "not_an_image" {
		t.Errorf("a project VM: %v", err)
	}
	if err := l.DeleteImage(t.Context(), "missing0000"); err != nil {
		t.Errorf("a missing image: %v", err)
	}
	if err := l.DeleteImage(t.Context(), "0123456789ab"); err != nil {
		t.Fatal(err)
	}
	if got, want := f.lines(), []string{"limactl delete -f devvm-img-0123456789ab"}; !slices.Equal(got, want) {
		t.Errorf("ran %q, want %q", got, want)
	}
}

func TestImageSize(t *testing.T) {
	l, _, _ := testLima(t, "darwin")
	if _, err := l.ImageSize(t.Context(), "x-0123456789abcd"); msg.IDOf(err) != "not_an_image" {
		t.Errorf("a project VM: %v", err)
	}
	if _, err := l.ImageSize(t.Context(), "0123456789ab"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a missing image: %v", err)
	}
	d := l.Dirs.LimaVM("devvm-img-0123456789ab")
	if err := os.MkdirAll(d, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(l.disk("devvm-img-0123456789ab"), make([]byte, 64<<10), 0o600); err != nil {
		t.Fatal(err)
	}
	if n, err := l.ImageSize(t.Context(), "0123456789ab"); err != nil || n < 64<<10 {
		t.Errorf("ImageSize = %d, %v; want at least its disk's 64 KiB", n, err)
	}
}

// An image's disk is the one Lima lists for its instance, in GiB; a
// project VM's name isn't an image's, and a missing image is
// fs.ErrNotExist.
func TestImageDisk(t *testing.T) {
	l, f, _ := testLima(t, "darwin")
	if _, err := l.ImageDisk(t.Context(), "x-0123456789abcd"); msg.IDOf(err) != "not_an_image" {
		t.Errorf("a project VM: %v", err)
	}
	if _, err := l.ImageDisk(t.Context(), "0123456789ab"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a missing image: %v", err)
	}
	f.out["limactl list --json"] = `{"name":"devvm-img-0123456789ab","status":"Stopped","disk":` + strconv.Itoa(4<<30) + "}\n"
	if gib, err := l.ImageDisk(t.Context(), "0123456789ab"); err != nil || gib != 4 {
		t.Errorf("ImageDisk = %g, %v; want 4", gib, err)
	}
}

// Linux hosts: an image whose disk project VMs are overlays of is never
// deleted. A running VM's QEMU holds its disk's write lock, which refuses
// qemu-img info unless it shares the disk (-U).
func TestDeleteImageInUse(t *testing.T) {
	l, f, _ := testLima(t, "linux")
	f.out["limactl list --json"] = listed
	f.fail = []string{"qemu-img info --output=json"}
	const vm vmname.VM = "devvm-img-x-0123456789abcd"
	for _, d := range []vmname.VM{"devvm-img-0123456789ab", vm} {
		if err := os.MkdirAll(l.Dirs.LimaVM(d), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(l.disk(d), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	f.out["qemu-img info -U --output=json "+l.disk(vm)] = `{"format":"qcow2","backing-filename":"` + l.disk("devvm-img-0123456789ab") + `"}`
	err := l.DeleteImage(t.Context(), "0123456789ab")
	if err == nil || msg.NamesOf(err) != "image_in_use key=0123456789ab vms="+vm.String() {
		t.Errorf("DeleteImage: %v", err)
	}
	if got := f.lines(); len(got) > 0 {
		t.Errorf("ran %q", got)
	}
}

func TestCreateVM(t *testing.T) {
	l, f, _ := testLima(t, "darwin")
	f.out["limactl list --json"] = `{"name":"devvm-img-0123456789ab","status":"Running","cpus":4,"memory":8589934592,"disk":107374182400}
{"name":"devvm-p-0123456789abcd","status":"Stopped","cpus":4,"memory":8589934592,"disk":107374182400,"config":{"mounts":[` +
		`{"location":"/my project","mountPoint":"/my project","writable":true},{"location":"/h/.claude","mountPoint":"/h/.claude"},` +
		`{"location":"/d/tools","mountPoint":"/mnt/devvm-tools"}],"ssh":{"forwardAgent":true}}}`
	err := l.CreateVM(t.Context(), "0123456789ab", backend.VMSpec{
		Name:  "devvm-p-0123456789abcd",
		Tools: "/d/tools", ToolsAt: "/mnt/devvm-tools", SSHPort: 23456,
		Want: backend.Want{
			Project:   "/my project",
			AgentDirs: []string{"/h/.claude"}, AgentForwarding: true, Size: backend.Size{CPUs: 6, MemoryGiB: 8, DiskGiB: 150},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	// The clone has its mounts and forwarding; only its size is edited.
	want := []string{
		"limactl stop devvm-img-0123456789ab",
		`limactl clone --tty=false devvm-img-0123456789ab devvm-p-0123456789abcd --mount-none` +
			` --set .mounts = [{"location":"/my project","writable":true},{"location":"/h/.claude","writable":false},{"location":"/d/tools","mountPoint":"/mnt/devvm-tools","writable":false}]` +
			` --set .ssh.forwardAgent=true --set .ssh.localPort=23456 --set ` + noForwardsSet() + ` --set .propagateProxyEnv=true`,
		"limactl edit --tty=false devvm-p-0123456789abcd --cpus 6 --disk 150",
	}
	if got := f.lines(); !slices.Equal(got, want) {
		t.Errorf("ran\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	// A disk smaller than its image's is refused, before anything's made.
	before := len(f.lines())
	err = l.CreateVM(t.Context(), "0123456789ab", backend.VMSpec{Name: "devvm-p-0123456789abcd", Want: backend.Want{Size: backend.Size{DiskGiB: 50}}})
	if msg.NamesOf(err) != "disk_below_image min=100 want=50" || len(f.lines()) != before {
		t.Errorf("a smaller disk: %v, ran %q", err, f.lines()[before:])
	}
	err = l.CreateVM(t.Context(), "0123456789ab", backend.VMSpec{Name: "devvm-q-0123456789abcd", Project: "/a,b"})
	if err == nil || msg.NamesOf(err) != "mount_comma path=/a,b" {
		t.Errorf("a comma: %v", err)
	}
	if err := l.CreateVM(t.Context(), "fedcba987654", backend.VMSpec{Name: "devvm-q-0123456789abcd"}); msg.IDOf(err) != "image_missing" {
		t.Errorf("no image: %v", err)
	}
	f.fail = []string{"limactl clone"}
	err = l.CreateVM(t.Context(), "0123456789ab", backend.VMSpec{Name: "devvm-q-0123456789abcd"})
	if le, ok := errors.AsType[*backend.LoggedError](err); !ok || le.Msg.ID() != "vm_create_failed" {
		t.Errorf("a failed clone: %v", err)
	}
}

// Linux hosts: a project VM's disk becomes an overlay of its image's,
// owner-only. macOS has none: APFS clones already share.
func TestOverlay(t *testing.T) {
	for _, host := range []string{"linux", "darwin"} {
		l, f, _ := testLima(t, host)
		const img, vm vmname.VM = "devvm-img-0123456789ab", "devvm-p-0123456789abcd"
		f.out["limactl list --json"] = `{"name":"` + img.String() + `","status":"Stopped"}` + "\n" + `{"name":"` + vm.String() + `","status":"Stopped"}`
		for _, d := range []vmname.VM{img, vm} {
			if err := os.MkdirAll(l.Dirs.LimaVM(d), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(l.disk(d), []byte("disk"), 0o644); err != nil { //nolint:gosec // a test's
				t.Fatal(err)
			}
		}
		f.out["qemu-img info -U --output=json "+l.disk(vm)] = `{"format":"qcow2"}`
		f.do = func(c call) {
			if c.argv[0] == "qemu-img" && c.argv[1] == "create" {
				if err := os.WriteFile(c.argv[len(c.argv)-1], []byte("overlay"), 0o644); err != nil { //nolint:gosec // as qemu-img would
					t.Error(err)
				}
			}
		}
		if err := l.CreateVM(t.Context(), "0123456789ab", backend.VMSpec{Name: vm}); err != nil {
			t.Fatal(err)
		}
		created := slices.Contains(f.lines(), "qemu-img create -q -f qcow2 -b "+l.disk(img)+" -F qcow2 "+l.disk(vm))
		if host == "linux" {
			if !created {
				t.Errorf("no overlay: %q", f.lines())
			}
			// The copy is gone; the overlay may hold tokens: owner only.
			b, err := os.ReadFile(l.disk(vm))
			if err != nil || string(b) != "overlay" {
				t.Errorf("the VM's disk: %q, %v", b, err)
			}
			if fi, err := os.Stat(l.disk(vm)); err != nil || fi.Mode().Perm() != 0o600 {
				t.Errorf("the overlay's mode: %v, %v", fi.Mode(), err)
			}
		} else if created || slices.ContainsFunc(f.calls, func(c call) bool { return c.argv[0] == "qemu-img" }) {
			t.Errorf("macOS ran qemu-img: %q", f.lines())
		}
	}
}

// A start edits what of a VM's Want differs, and only that: its size
// (a disk only grows, a smaller one refused), its agent folders, keeping
// its other mounts and an agent folder's own as it was, and its agent
// forwarding.
func TestWantEdits(t *testing.T) {
	var in instance
	if err := json.Unmarshal([]byte(`{"name":"v","status":"Stopped","cpus":4,"memory":8589934592,"disk":107374182400,
		"config":{"mounts":[{"location":"/p","writable":true},{"location":"/h/.claude","mountPoint":"/h/.claude"},{"location":"/d/tools","mountPoint":"/mnt/devvm-tools"}],"ssh":{"forwardAgent":false}}}`), &in); err != nil {
		t.Fatal(err)
	}
	claude := []string{"/h/.claude"}
	for _, tc := range []struct {
		want backend.Want
		opts string // the edit's options, or the error
	}{
		{backend.Want{Project: "/p", AgentDirs: claude}, ""},
		{backend.Want{Project: "/p", AgentDirs: claude, Size: backend.Size{CPUs: 4, MemoryGiB: 8, DiskGiB: 100}}, ""},
		{backend.Want{Project: "/p", AgentDirs: claude, Size: backend.Size{CPUs: 6, MemoryGiB: 8, DiskGiB: 150}}, "--cpus 6 --disk 150"},
		{backend.Want{Project: "/p", AgentDirs: claude, Size: backend.Size{MemoryGiB: 3.5}}, "--memory 3.5"},
		{backend.Want{Project: "/p", AgentDirs: claude, Size: backend.Size{DiskGiB: 50}}, "disk_shrink have=100 vm=v want=50"},
		{
			backend.Want{Project: "/p", AgentDirs: []string{"/h/.codex"}},
			`--set .mounts = [{"location":"/p","writable":true},{"location":"/d/tools","mountPoint":"/mnt/devvm-tools"},{"location":"/h/.codex","writable":false}]`,
		},
		{backend.Want{Project: "/p"}, `--set .mounts = [{"location":"/p","writable":true},{"location":"/d/tools","mountPoint":"/mnt/devvm-tools"}]`},
		{backend.Want{Project: "/p", AgentDirs: []string{"/h/a,b"}}, "mount_comma path=/h/a,b"},
		{backend.Want{Project: "/p", AgentDirs: claude, AgentForwarding: true}, "--set .ssh.forwardAgent=true"},
		{
			backend.Want{Project: "/p", AgentForwarding: true, Size: backend.Size{CPUs: 2}},
			`--cpus 2 --set .mounts = [{"location":"/p","writable":true},{"location":"/d/tools","mountPoint":"/mnt/devvm-tools"}] --set .ssh.forwardAgent=true`,
		},
		// The project folder moved: its mount alone changes, in the
		// same --set as the rest, the project's first.
		{
			backend.Want{Project: "/q", AgentDirs: claude},
			`--set .mounts = [{"location":"/q","writable":true},{"location":"/d/tools","mountPoint":"/mnt/devvm-tools"},{"location":"/h/.claude","mountPoint":"/h/.claude","writable":false}]`,
		},
		{backend.Want{Project: "/q,r", AgentDirs: claude}, "mount_comma path=/q,r"},
	} {
		opts, err := wantEdits(in, tc.want)
		got := strings.Join(opts, " ")
		if err != nil {
			got = msg.NamesOf(err)
		}
		if got != tc.opts {
			t.Errorf("wantEdits(%+v): %q, want %q", tc.want, got, tc.opts)
		}
	}
}

// A vz image's clone mounts the project folder by its device and inode,
// which its first start keeps: nothing but its size is edited.
func TestCreateVMByInode(t *testing.T) {
	l, f, _ := testLima(t, "darwin")
	f.out["limactl list --json"] = `{"name":"devvm-img-0123456789ab","status":"Stopped","vmType":"vz","cpus":4,"memory":8589934592,"disk":107374182400}
{"name":"devvm-p-0123456789abcd","status":"Stopped","vmType":"vz","cpus":4,"memory":8589934592,"disk":107374182400,"config":{"mounts":[` +
		`{"location":"/.vol/16777232/4242","mountPoint":"/my project","writable":true,"9p":{"cache":"mmap"}}]}}`
	err := l.CreateVM(t.Context(), "0123456789ab", backend.VMSpec{
		Name: "devvm-p-0123456789abcd", SSHPort: 23456,
		Want: backend.Want{Project: "/my project", ProjectID: "16777232:4242:1.2", Size: backend.Size{CPUs: 6}},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		`limactl clone --tty=false devvm-img-0123456789ab devvm-p-0123456789abcd --mount-none` +
			` --set .mounts = [{"location":"/.vol/16777232/4242","mountPoint":"/my project","writable":true}]` +
			` --set .ssh.forwardAgent=false --set .ssh.localPort=23456 --set ` + noForwardsSet() + ` --set .propagateProxyEnv=true`,
		"limactl edit --tty=false devvm-p-0123456789abcd --cpus 6",
	}
	if got := f.lines(); !slices.Equal(got, want) {
		t.Errorf("ran\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// On vz the project folder is mounted by its device and inode (/.vol),
// at its path in the VM, and a start edits it only when the folder
// recorded or its path differs, whatever limactl list fills in; QEMU's
// is by its path, as is one without a recorded folder.
func TestProjectMountByInode(t *testing.T) {
	// Its sshfs and 9p settings: Lima's defaults, which limactl list fills
	// in, and one of the VM's own of each.
	vol := `{"location":"/.vol/16777232/4242","mountPoint":"/p","writable":true,"sshfs":{"cache":true,"sftpDriver":"builtin"},"9p":{"cache":"mmap","msize":"512KiB"}}`
	tools := `{"location":"/d/tools","mountPoint":"/mnt/devvm-tools"}`
	kept := `"writable":true,"9p":{"msize":"512KiB"},"sshfs":{"sftpDriver":"builtin"}}` // the VM's own of what the mount it replaces had
	vm := func(vmType, project string) instance {
		t.Helper()
		var in instance
		if err := json.Unmarshal([]byte(`{"name":"v","status":"Stopped","vmType":"`+vmType+`","cpus":4,"memory":8589934592,"disk":107374182400,
			"config":{"mounts":[`+project+`,`+tools+`]}}`), &in); err != nil {
			t.Fatal(err)
		}
		return in
	}
	id := "16777232:4242:1700000000.000000001"
	for _, tc := range []struct {
		name string
		in   instance
		want backend.Want
		opts string // the edit's options, or the error
	}{
		{"vz, as it is", vm("vz", vol), backend.Want{Project: "/p", ProjectID: id}, ""},
		{
			"vz, another folder at its path", vm("vz", vol),
			backend.Want{Project: "/p", ProjectID: "16777232:99:1.2"},
			`--set .mounts = [{"location":"/.vol/16777232/99","mountPoint":"/p",` + kept + `,` + tools + `]`,
		},
		{
			// macOS numbers its volumes' devices anew at boot: the folder
			// as devvm records it now, never the old number's.
			"vz, its device numbered anew", vm("vz", vol),
			backend.Want{Project: "/p", ProjectID: "16777233:4242:1700000000.000000001"},
			`--set .mounts = [{"location":"/.vol/16777233/4242","mountPoint":"/p",` + kept + `,` + tools + `]`,
		},
		{
			"vz, the folder moved", vm("vz", vol),
			backend.Want{Project: "/q", ProjectID: id},
			`--set .mounts = [{"location":"/.vol/16777232/4242","mountPoint":"/q",` + kept + `,` + tools + `]`,
		},
		{"vz, moved to a path with a comma", vm("vz", vol), backend.Want{Project: "/q,r", ProjectID: id}, "mount_comma path=/q,r"},
		{
			"vz, by its path before", vm("vz", `{"location":"/p","mountPoint":"/p","writable":true}`),
			backend.Want{Project: "/p", ProjectID: id},
			`--set .mounts = [{"location":"/.vol/16777232/4242","mountPoint":"/p","writable":true},` + tools + `]`,
		},
		{
			"vz, no folder recorded", vm("vz", vol),
			backend.Want{Project: "/p"},
			`--set .mounts = [{"location":"/p",` + kept + `,` + tools + `]`,
		},
		{"vz, --clone", vm("vz", vol), backend.Want{}, `--set .mounts = [` + tools + `]`},
		{"qemu, by its path", vm("qemu", `{"location":"/p","mountPoint":"/p","writable":true}`), backend.Want{Project: "/p", ProjectID: id}, ""},
	} {
		opts, err := wantEdits(tc.in, tc.want)
		got := strings.Join(opts, " ")
		if err != nil {
			got = msg.NamesOf(err)
		}
		if got != tc.opts {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.opts)
		}
	}
	if p := vm("vz", vol).backend().Project; p != "/p" {
		t.Errorf("a vz VM's project folder: %q, want its path in the VM", p)
	}
}

// On QEMU the project folder's 9p mount gets the cache mode its Want asks
// for, compared with what limactl list fills in: an edit only where it
// differs, keeping every setting devvm doesn't set; a Want without one
// leaves the mount's as it is, and vz's virtiofs, or a mount that isn't
// 9p, has none to set.
func TestProjectCache(t *testing.T) {
	// As real Lima's limactl list has a QEMU VM's mounts (testdata/golden/linux).
	filled := func(loc, cache string, writable bool) string {
		return `{"location":"` + loc + `","mountPoint":"` + loc + `","writable":` + strconv.FormatBool(writable) +
			`,"sshfs":{"cache":true,"followSymlinks":false,"sftpDriver":""},` +
			`"9p":{"securityModel":"none","protocolVersion":"9p2000.L","msize":"128KiB","cache":"` + cache + `"}}`
	}
	claude := filled("/h/.claude", "fscache", false)
	tools := `{"location":"/d/tools","mountPoint":"/mnt/devvm-tools","writable":false}`
	vm := func(vmType, mountType, project string) instance {
		t.Helper()
		var in instance
		if err := json.Unmarshal([]byte(`{"name":"v","status":"Stopped","vmType":"`+vmType+`","cpus":4,"memory":8589934592,"disk":107374182400,
			"config":{"mountType":"`+mountType+`","mounts":[`+project+`,`+claude+`,`+tools+`]}}`), &in); err != nil {
			t.Fatal(err)
		}
		return in
	}
	// The project mount devvm writes: its own fields and the cache mode it
	// chose; what limactl list filled in at Lima's defaults stays out.
	rewritten := func(loc, cache string) string {
		if cache == "" {
			return `{"location":"` + loc + `","writable":true}`
		}
		return `{"location":"` + loc + `","writable":true,"9p":{"cache":"` + cache + `"}}`
	}
	keptClaude := `{"location":"/h/.claude","mountPoint":"/h/.claude","writable":false}`
	dirs := []string{"/h/.claude"}
	for _, tc := range []struct {
		name string
		in   instance
		want backend.Want
		opts string // the edit's options
	}{
		{"qemu, none chosen, as it is", vm("qemu", "", filled("/p", "none", true)), backend.Want{Project: "/p", ProjectCache: "none", AgentDirs: dirs}, ""},
		{"qemu, mmap chosen, Lima's default", vm("qemu", "", filled("/p", "mmap", true)), backend.Want{Project: "/p", ProjectCache: "mmap", AgentDirs: dirs}, ""},
		{"qemu, none set, left as it is", vm("qemu", "", filled("/p", "mmap", true)), backend.Want{Project: "/p", AgentDirs: dirs}, ""},
		{
			"qemu, none chosen over mmap", vm("qemu", "", filled("/p", "mmap", true)),
			backend.Want{Project: "/p", ProjectCache: "none", AgentDirs: dirs},
			`--set .mounts = [` + rewritten("/p", "none") + `,` + tools + `,` + keptClaude + `]`,
		},
		{
			"qemu, mmap chosen over none", vm("qemu", "9p", filled("/p", "none", true)),
			backend.Want{Project: "/p", ProjectCache: "mmap", AgentDirs: dirs},
			`--set .mounts = [` + rewritten("/p", "mmap") + `,` + tools + `,` + keptClaude + `]`,
		},
		{
			"qemu, no 9p settings listed", vm("qemu", "", `{"location":"/p","writable":true}`),
			backend.Want{Project: "/p", ProjectCache: "none", AgentDirs: dirs},
			`--set .mounts = [{"location":"/p","writable":true,"9p":{"cache":"none"}},` + tools + `,` + keptClaude + `]`,
		},
		{"vz: virtiofs, nothing to set", vm("vz", "", filled("/p", "mmap", true)), backend.Want{Project: "/p", ProjectCache: "none", AgentDirs: dirs}, ""},
		{"qemu, not 9p", vm("qemu", "reverse-sshfs", filled("/p", "mmap", true)), backend.Want{Project: "/p", ProjectCache: "none", AgentDirs: dirs}, ""},
		{"qemu, --clone", vm("qemu", "", filled("/p", "mmap", true)), backend.Want{ProjectCache: "none", AgentDirs: dirs}, `--set .mounts = [` + tools + `,` + keptClaude + `]`},
	} {
		opts, err := wantEdits(tc.in, tc.want)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got := strings.Join(opts, " "); got != tc.opts {
			t.Errorf("%s:\n%s\nwant\n%s", tc.name, got, tc.opts)
		}
	}
	// The folder moved: the new mount gets the mode, and the old one's
	// other settings, at its own path (Lima's mountPoint is devvm's to set).
	opts, err := wantEdits(vm("qemu", "", filled("/p", "mmap", true)), backend.Want{Project: "/q", ProjectCache: "none", AgentDirs: dirs})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(opts, " "); got != `--set .mounts = [`+rewritten("/q", "none")+`,`+tools+`,`+keptClaude+`]` {
		t.Errorf("moved: %s", got)
	}
	// None chosen, Lima's default isn't written in, so a later Lima's
	// reaches it; a mode of the VM's own moves with it.
	opts, _ = wantEdits(vm("qemu", "", filled("/p", "mmap", true)), backend.Want{Project: "/q", AgentDirs: dirs})
	if got := strings.Join(opts, " "); got != `--set .mounts = [`+rewritten("/q", "")+`,`+tools+`,`+keptClaude+`]` {
		t.Errorf("moved, none chosen: %s", got)
	}
	opts, _ = wantEdits(vm("qemu", "", filled("/p", "loose", true)), backend.Want{Project: "/q", AgentDirs: dirs})
	if got := strings.Join(opts, " "); got != `--set .mounts = [`+rewritten("/q", "loose")+`,`+tools+`,`+keptClaude+`]` {
		t.Errorf("moved, its own mode: %s", got)
	}
	// An unchosen VM's unrelated rewrite (another agent's folder) writes no
	// cache mode in, and none of what limactl list filled in.
	opts, _ = wantEdits(vm("qemu", "", filled("/p", "mmap", true)), backend.Want{Project: "/p", AgentDirs: []string{"/h/.codex"}})
	if got := strings.Join(opts, " "); got != `--set .mounts = [{"location":"/p","mountPoint":"/p","writable":true},`+tools+`,{"location":"/h/.codex","writable":false}]` {
		t.Errorf("an unrelated rewrite: %s", got)
	}
	// What a VM's project mount has, as devvm reads it: Lima's mmap where
	// none is listed, and nothing on vz.
	for _, tc := range []struct {
		in   instance
		want string
	}{
		{vm("qemu", "", filled("/p", "none", true)), "none"},
		{vm("qemu", "", filled("/p", "mmap", true)), "mmap"},
		{vm("qemu", "", `{"location":"/p","writable":true}`), "mmap"},
		{vm("vz", "", filled("/p", "mmap", true)), ""},
		{vm("qemu", "reverse-sshfs", filled("/p", "mmap", true)), ""},
	} {
		if got := tc.in.backend().ProjectCache; got != tc.want {
			t.Errorf("%s: ProjectCache %q, want %q", tc.in.Config.Mounts[0].Location, got, tc.want)
		}
	}
}

// Mounts read from limactl list and written back keep what devvm sets, in
// its order, then the VM's own settings by name, and drop what limactl
// filled in at Lima's defaults (as real Lima's golden fixture has them),
// so a later Lima's defaults reach them.
func TestMountRoundTrip(t *testing.T) {
	for _, tc := range []struct{ in, out string }{
		{
			`{"location":"/p","mountPoint":"/p","writable":true,"sshfs":{"cache":true,"followSymlinks":false,"sftpDriver":""},` +
				`"9p":{"securityModel":"none","protocolVersion":"9p2000.L","msize":"128KiB","cache":"mmap"}}`,
			`{"location":"/p","mountPoint":"/p","writable":true}`,
		},
		{
			`{"location":"/t","writable":false,"9p":{"msize":"128KiB","cache":"fscache"}}`,
			`{"location":"/t","writable":false}`,
		},
		{
			`{"location":"/p","writable":true,"sshfs":{"cache":false,"sftpDriver":""},"9p":{"securityModel":"mapped-xattr","msize":"128KiB","cache":"none"},"x":1}`,
			`{"location":"/p","writable":true,"9p":{"cache":"none","securityModel":"mapped-xattr"},"sshfs":{"cache":false}}`, // x: a setting devvm doesn't know, left to Lima
		},
		{`{"location":"/t","9p":{"cache":"mmap"}}`, `{"location":"/t","9p":{"cache":"mmap"}}`}, // read-only by default: mmap is its own
	} {
		var m mount
		if err := json.Unmarshal([]byte(tc.in), &m); err != nil {
			t.Fatal(err)
		}
		if out, err := json.Marshal(m); err != nil || string(out) != tc.out {
			t.Errorf("%s\nwritten back as\n%s, %v\nwant\n%s", tc.in, out, err, tc.out)
		}
	}
	// Every mount real Lima lists has only its defaults filled in.
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "golden", "linux", "limactl-list-stopped.json"))
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	for {
		var raw struct {
			Config struct {
				Mounts []json.RawMessage `json:"mounts"`
			} `json:"config"`
		}
		if err := dec.Decode(&raw); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		for _, r := range raw.Config.Mounts {
			var m mount
			if err := json.Unmarshal(r, &m); err != nil {
				t.Fatal(err)
			}
			if m.NineP != nil || m.rest != nil {
				t.Errorf("%s keeps %+v %v: Lima's defaults changed", r, m.NineP, m.rest)
			}
		}
	}
}

// Lima forwards nothing: every guest port, TCP or UDP, is ignored on
// 127.0.0.1 (::1 too), 0.0.0.0 and ::, before Lima's own rule.
func TestNoForwardsSet(t *testing.T) {
	want := `.portForwards = [{"guestIP":"127.0.0.1","guestPortRange":[1,65535],"proto":"any","ignore":true},` +
		`{"guestIP":"0.0.0.0","guestPortRange":[1,65535],"proto":"any","ignore":true},` +
		`{"guestIP":"::","guestPortRange":[1,65535],"proto":"any","ignore":true}]`
	if got := noForwardsSet(); got != want {
		t.Errorf("noForwardsSet() =\n%s\nwant\n%s", got, want)
	}
}

// SSH is what ssh, links and devvm's forwarder reach a running VM by:
// this machine's loopback at the port Lima lists, and Lima's own key
// (_config/user), which every VM authorizes, whatever address, port and
// keys the ssh config that the VM's hostagent writes names; a stopped VM
// has none. It runs nothing but limactl list: nothing of the VM's config
// changes.
func TestSSH(t *testing.T) {
	l, f, _ := testLima(t, "darwin")
	cfg := filepath.Join(t.TempDir(), "ssh.config")
	// As a hostagent the VM took over could write it: host keys unchecked,
	// a shared connection, a command to run, and login options that would
	// offer your agent's keys and ask for a password. Only the user counts.
	content := "Host lima-v\n  IdentityFile \"/h/.ssh/id_ed25519\"\n  IdentityFile \"/h/.lima/_config/user\"\n  StrictHostKeyChecking no\n  UserKnownHostsFile /dev/null\n" +
		"  NoHostAuthenticationForLocalhost yes\n  PreferredAuthentications keyboard-interactive\n  Compression yes\n  BatchMode no\n  IdentitiesOnly no\n" +
		"  ControlMaster auto\n  ControlPath \"/h/.lima/v/ssh.sock\"\n  ControlPersist yes\n  PermitLocalCommand yes\n  LocalCommand touch /x/ran\n" +
		"  User cj\n  Hostname 10.0.0.9\n  Port 22\n"
	if err := os.WriteFile(cfg, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	f.out["limactl list --json"] = `{"name":"v","status":"Running","sshLocalPort":41083,"sshConfigFile":"` + cfg + `"}
{"name":"s","status":"Stopped"}`
	got, err := l.SSH(t.Context(), "v")
	// Lima's key, alone, on loopback at the port Lima lists.
	want := backend.SSHTarget{Host: "127.0.0.1", Port: 41083, User: "cj", Key: filepath.Join(l.Dirs.Lima, "_config", "user"), ConfigFile: cfg, Options: []backend.SSHOption{
		{Key: "IdentitiesOnly", Value: "yes"},
		{Key: "PreferredAuthentications", Value: "publickey"},
		{Key: "BatchMode", Value: "yes"},
		{Key: "GSSAPIAuthentication", Value: "no"},
		{Key: "Compression", Value: "no"},
		{Key: "Ciphers", Value: `"^aes128-gcm@openssh.com,aes256-gcm@openssh.com"`},
	}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("SSH: %+v, %v; want %+v", got, err, want)
	}
	if _, err := l.SSH(t.Context(), "s"); msg.IDOf(err) != "vm_not_running" {
		t.Errorf("SSH to a stopped VM: %v", err)
	}
	for _, c := range f.lines() {
		if c != "limactl list --json" {
			t.Errorf("ran %q", c)
		}
	}
}

// What a hostagent the VM took over can leave at its ssh config, a FIFO
// or a file past its cap made of short lines, fails SSH at once, never
// waiting on the FIFO.
func TestSSHConfigHostile(t *testing.T) {
	l, f, _ := testLima(t, "darwin")
	cfg := filepath.Join(t.TempDir(), "ssh.config")
	f.out["limactl list --json"] = `{"name":"v","status":"Running","sshLocalPort":41083,"sshConfigFile":"` + cfg + `"}`
	if err := syscall.Mkfifo(cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := l.SSH(t.Context(), "v"); !errors.Is(err, safefile.ErrNotRegular) {
		t.Errorf("SSH with a FIFO for its config: %v", err)
	}
	if err := os.Remove(cfg); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg, []byte(strings.Repeat("  Port 22\n", sshConfigMax/10+1)+"  User cj\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := l.SSH(t.Context(), "v"); !errors.Is(err, safefile.ErrTooLong) {
		t.Errorf("SSH with a config past its cap: %v", err)
	}
}

// Exec quotes the folder and each argument for the guest's shell, and
// carries the agent it's given, or none: never devvm's own SSH_AUTH_SOCK,
// which no other limactl command gets either.
func TestExecAgent(t *testing.T) {
	l, f, _ := testLima(t, "darwin")
	t.Setenv("SSH_AUTH_SOCK", "/user/agent")
	if err := l.Exec(t.Context(), "v", []string{"echo", "it's $HOME"}, backend.ExecOpts{Dir: "/my dir"}); err != nil {
		t.Fatal(err)
	}
	want := []string{"limactl", "shell", "--start=false", "--workdir", "/", "v", "sh", "-c", `cd '/my dir' && exec 'echo' 'it'\''s $HOME'`}
	if got := f.calls[0].argv; !slices.Equal(got, want) {
		t.Errorf("Exec ran %q, want %q", got, want)
	}
	if v, ok := envOf(f.calls[0], "SSH_AUTH_SOCK"); ok {
		t.Errorf("Exec without an agent: SSH_AUTH_SOCK=%q", v)
	}
	if err := l.Exec(t.Context(), "v", []string{"true"}, backend.ExecOpts{Agent: "/d/agent.sock"}); err != nil {
		t.Fatal(err)
	}
	if v, _ := envOf(f.calls[1], "SSH_AUTH_SOCK"); v != "/d/agent.sock" {
		t.Errorf("Exec with devvm's agent: SSH_AUTH_SOCK=%q", v)
	}
	if _, err := l.Inspect(t.Context(), "v"); err == nil {
		t.Fatal("Inspect found a VM the fake has none of")
	}
	if v, ok := envOf(f.calls[2], "SSH_AUTH_SOCK"); ok {
		t.Errorf("limactl list: SSH_AUTH_SOCK=%q", v)
	}
}

// Every limactl shell devvm runs, Exec's and the builds' alike,
// says --start=false, so limactl never asks in a terminal to start a
// stopped VM itself (its default is yes), which would start it past
// devvm's checks: unconfined, and mounting a project folder that's gone
// or replaced. Other commands are as given.
func TestShellNeverStarts(t *testing.T) {
	l, f, _ := testLima(t, "darwin")
	if err := l.Exec(t.Context(), "v", []string{"true"}, backend.ExecOpts{}); err != nil {
		t.Fatal(err)
	}
	for name, args := range map[string][]string{
		"Exec":    f.calls[0].argv[1:],
		"limactl": l.limactl(t.Context(), "shell", "--workdir", "/", "v", "sync").Args[1:],
	} {
		if len(args) < 2 || args[0] != "shell" || args[1] != "--start=false" {
			t.Errorf("%s ran limactl %q, want shell --start=false first", name, args)
		}
	}
	if got := l.limactl(t.Context(), "stop", "v").Args[1:]; !slices.Equal(got, []string{"stop", "v"}) {
		t.Errorf("stop ran limactl %q", got)
	}
}

// Exec ends with its context though limactl shell leaves a child that
// holds its output open, as its ssh does once limactl is killed, and
// output that a child held past limactl's own success is an error, never
// a whole answer. A real limactl stand-in, on the real clock, as os/exec
// runs it.
func TestExecHeldOutput(t *testing.T) {
	l, _, _ := testLima(t, "darwin")
	l.Runner = logRunner{}
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, c := range []struct {
		name, script string
		wait         time.Duration
	}{
		{"killed", "sleep 30 & echo started; wait", 3 * time.Second},
		{"ended", "sleep 30 & echo started; exit 0", time.Minute},
	} {
		// It prints the mark first, as the VM's shell does (inGuest).
		mark := "for a; do :; done; eval \"${a%% && *}\"\n"
		if err := exectest.WriteFile(filepath.Join(bin, "limactl"), []byte("#!/bin/sh\n"+mark+c.script+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), c.wait)
		var out strings.Builder
		start := time.Now()
		err := l.Exec(ctx, "v", []string{"true"}, backend.ExecOpts{Stdout: &out})
		cancel()
		if d := time.Since(start); err == nil || d > 10*time.Second || out.String() != "started\n" {
			t.Errorf("%s: %v after %s, printed %q", c.name, err, d, out.String())
		}
	}
}

// Exec sets the COLORTERM it's given in the guest's shell, quoted, before
// the command, which limactl shell's own SendEnv doesn't
// (lima-vm/lima#2208); with none, it's as it was.
func TestExecColorTerm(t *testing.T) {
	for _, c := range []struct {
		colorTerm string
		exec      string
	}{
		{"", `cd '/p' && exec 'tput' 'colors'`},
		{"truecolor", `cd '/p' && export COLORTERM='truecolor' && exec 'tput' 'colors'`},
		{"24bit", `cd '/p' && export COLORTERM='24bit' && exec 'tput' 'colors'`},
		{"it's", `cd '/p' && export COLORTERM='it'\''s' && exec 'tput' 'colors'`},
	} {
		l, f, _ := testLima(t, "darwin")
		if err := l.Exec(t.Context(), "v", []string{"tput", "colors"}, backend.ExecOpts{Dir: "/p", ColorTerm: c.colorTerm}); err != nil {
			t.Fatal(err)
		}
		want := []string{"limactl", "shell", "--start=false", "--workdir", "/", "v", "sh", "-c", c.exec}
		if got := f.calls[0].argv; !slices.Equal(got, want) {
			t.Errorf("Exec with COLORTERM %q ran %q, want %q", c.colorTerm, got, want)
		}
	}
}

// Exec gives limactl shell the command's streams as they are, so a
// terminal's files reach it as files: limactl shell gives the command a
// terminal in the VM (ssh -t) only when its own stdout is one, which an
// agent's login on a terminal needs (backend.ExecOpts).
func TestExecStreamsAsGiven(t *testing.T) {
	l, f, _ := testLima(t, "darwin")
	out, err := os.CreateTemp(t.TempDir(), "stdout")
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	errOut, err := os.CreateTemp(t.TempDir(), "stderr")
	if err != nil {
		t.Fatal(err)
	}
	defer errOut.Close()
	if err := l.Exec(t.Context(), "v", []string{"true"}, backend.ExecOpts{Stdout: out, Stderr: errOut}); err != nil {
		t.Fatal(err)
	}
	if c := f.calls[0]; c.stdout != io.Writer(out) || c.stderr != io.Writer(errOut) {
		t.Errorf("Exec's limactl got stdout %v and stderr %v, want the files as given", c.stdout, c.stderr)
	}
}

// devvm limactl passes the user's environment on, but on devvm's Lima home
// and without the user's SSH agent, which a shared ssh connection it
// opened would carry into devvm's own sessions.
func TestLimactlEnv(t *testing.T) {
	env := limactlEnv([]string{"PATH=/bin", "SSH_AUTH_SOCK=/user/agent", "LIMA_HOME=/mine"}, paths.Dirs{Lima: "/d/lima"})
	if want := []string{"PATH=/bin", "LIMA_HOME=/d/lima"}; !slices.Equal(env, want) {
		t.Errorf("limactlEnv = %q, want %q", env, want)
	}
}

// Against the limactl stub: a VM Lima reports as broken (its start cut
// short before its hostagent answers) is stopped with --force, which
// limactl stop alone refuses.
func TestStubStopBroken(t *testing.T) {
	l, _, stubs := stubLima(t)
	const vm = "devvm-p-0123456789abcd"
	stubs.VM(t, vm, "Broken")
	if err := l.Stop(t.Context(), vm); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range stubs.Calls(t) {
		if c != "limactl list --json" {
			got = append(got, c)
		}
	}
	if want := []string{"limactl stop --force " + vm}; !slices.Equal(got, want) {
		t.Errorf("calls %q, want %q", got, want)
	}
}

// stubCalls is the stub's calls but list --json's.
func stubCalls(t *testing.T, stubs *stubtest.Stubs) []string {
	t.Helper()
	var got []string
	for _, c := range stubs.Calls(t) {
		if c != "limactl list --json" {
			got = append(got, c)
		}
	}
	return got
}

// Against the limactl stub: a VM whose start was cut short while its
// hostagent starts QEMU (broken: a hostagent, no driver yet) is waited
// for, and stopped as it then is, running: forced at once, the hostagent
// would go and leave QEMU running without it.
func TestStubStopStarting(t *testing.T) {
	l, _, stubs := stubLima(t)
	l.DriverWait = 10 * time.Second
	const vm = "devvm-p-0123456789abcd"
	stubs.VM(t, vm, "Broken")
	stubs.PIDs(t, vm, 4242, 0)
	go func() {
		time.Sleep(300 * time.Millisecond)
		stubs.VM(t, vm, "Running")
	}()
	if err := l.Stop(t.Context(), vm); err != nil {
		t.Fatal(err)
	}
	if got, want := stubCalls(t, stubs), []string{"limactl stop " + vm}; !slices.Equal(got, want) {
		t.Errorf("calls %q, want %q", got, want)
	}
}

// Against the limactl stub: a VM whose QEMU runs on without its hostagent
// (broken), which a new start can't start, is stopped with --force first.
func TestStubStartOrphanedDriver(t *testing.T) {
	l, _, stubs := stubLima(t)
	const vm = "devvm-p-0123456789abcd"
	stubs.VM(t, vm, "Broken")
	stubs.PIDs(t, vm, 0, 4242)
	if err := l.Start(t.Context(), vm, backend.Want{}, backend.Confinement{}); err != nil {
		t.Fatal(err)
	}
	got := stubCalls(t, stubs)
	if len(got) < 2 || got[0] != "limactl stop --force "+vm || !slices.Contains(got, "limactl start --tty=false "+vm) {
		t.Errorf("calls %q, want a forced stop, then the start", got)
	}
}

// Against the limactl stub: VMs stop, start and go.
func TestStubLifecycle(t *testing.T) {
	l, _, stubs := stubLima(t)
	ctx := t.Context()
	const vm = "devvm-p-0123456789abcd"
	stubs.VM(t, vm, "Stopped")
	if err := l.Start(ctx, vm, backend.Want{}, backend.Confinement{}); err != nil {
		t.Fatal(err)
	}
	if in, err := l.Inspect(ctx, vm); err != nil || in.Status != backend.StatusRunning {
		t.Errorf("after Start: %+v, %v", in, err)
	}
	// Started without its proxy: running, not confined.
	if r, err := l.Running(ctx, vm); err != nil || r.Confined || r.ID == "" {
		t.Errorf("Running after a direct Start: %+v, %v", r, err)
	}
	if err := l.Start(ctx, vm, backend.Want{}, backend.Confinement{}); err != nil {
		t.Fatal(err)
	}
	if err := l.Stop(ctx, vm); err != nil {
		t.Fatal(err)
	}
	if err := l.Stop(ctx, vm); err != nil {
		t.Fatal(err)
	}
	if err := l.Delete(ctx, vm); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range stubs.Calls(t) {
		if c != "limactl list --json" {
			got = append(got, c)
		}
	}
	// Lima's own forwards turned off, once.
	want := []string{"limactl edit --tty=false " + vm + " --set " + noForwardsSet(), "limactl start --tty=false " + vm, "limactl stop " + vm, "limactl delete -f " + vm}
	if !slices.Equal(got, want) {
		t.Errorf("calls %q, want %q", got, want)
	}
	// A project VM's folder, its start record with it, is its teardown's.
	if _, err := os.Stat(l.Dirs.VM(vm).Started()); err != nil {
		t.Errorf("its start record: %v", err)
	}
}

// instanceFiles gives vm's folder in l's Lima home these files, as Lima
// (and the stub) keeps them, and makes it if need be.
func instanceFiles(t *testing.T, l *Lima, vm vmname.VM, files ...string) {
	t.Helper()
	dir := l.Dirs.LimaVM(vm)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		text := vm.String() // the stub's own names its instance
		if f == "disk" {
			text = "the old machine's"
		}
		if err := os.WriteFile(filepath.Join(dir, f), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// Against the limactl stub: a stopped VM's instance is renamed, its
// size with it, and a running one, a name too long for its socket, one
// that's taken or a failed rename is refused, changing nothing. Its old
// machine, set aside under its VM's aside name, is no stray while its VM
// has state.
func TestStubRename(t *testing.T) {
	l, _, stubs := stubLima(t)
	ctx := t.Context()
	const vm, other = "devvm-p-0123456789abcd", "devvm-q-0123456789abcd"
	aside, _ := vmname.VM(vm).Aside()
	stubs.VM(t, vm, "Running")
	stubs.VM(t, other, "Stopped")
	stubs.Size(t, vm, 2, 4294967296, 107374182400)
	if err := l.Rename(ctx, vm, aside); err == nil || msg.IDOf(err) != "" {
		t.Errorf("running: %v", err)
	}
	stubs.VM(t, vm, "Stopped")
	if err := l.Rename(ctx, vm, vmname.VM(strings.Repeat("x", l.NameMax()+1))); msg.IDOf(err) != "lima_home_too_long" {
		t.Errorf("too long: %v", err)
	}
	if err := l.Rename(ctx, vm, aside); msg.IDOf(err) != "rename_failed" {
		t.Errorf("without its folder: %v", err)
	}
	instanceFiles(t, l, vm, "lima.yaml", "disk", "stub-instance")
	if err := l.Rename(ctx, vm, other); err == nil || msg.IDOf(err) != "" {
		t.Errorf("taken: %v", err)
	}
	if err := l.Rename(ctx, vm, aside); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Inspect(ctx, vm); !errors.Is(err, backend.ErrNotFound) {
		t.Errorf("%s after the rename: %v", vm, err)
	}
	in, err := l.Inspect(ctx, aside)
	if err != nil || in.Size.CPUs != 2 || in.Status != backend.StatusStopped || in.Partial {
		t.Errorf("%s: %+v, %v", aside, in, err)
	}
	if err := l.Delete(ctx, other); err != nil {
		t.Fatal(err)
	}
	strays, err := l.Strays(ctx)
	if err != nil || len(strays) != 1 || strays[0].Name != aside {
		t.Errorf("without its VM's state, strays %+v, %v", strays, err)
	}
	if err := os.MkdirAll(l.Dirs.VM(vm).Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(l.Dirs.VM(vm).State(), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if strays, err := l.Strays(ctx); err != nil || len(strays) != 0 {
		t.Errorf("with its VM's state, strays %+v, %v", strays, err)
	}
}

// Nothing touches an instance's folder while a limactl has its lock, as
// one that a killed devvm left running does: a delete and a rename, from
// the name or to it, wait for it to end, and leave no lock's file. Another
// VM's doesn't matter.
func TestInstanceLock(t *testing.T) {
	const vm, other = "devvm-p-0123456789abcd", "devvm-q-0123456789abcd"
	aside, _ := vmname.VM(vm).Aside()
	for name, c := range map[string]struct {
		held vmname.VM
		do   func(ctx context.Context, l *Lima) error
		wait bool
	}{
		"delete":           {vm, func(ctx context.Context, l *Lima) error { return l.Delete(ctx, vm) }, true},
		"rename from":      {vm, func(ctx context.Context, l *Lima) error { return l.Rename(ctx, vm, aside) }, true},
		"rename to":        {aside, func(ctx context.Context, l *Lima) error { return l.Rename(ctx, vm, aside) }, true},
		"another's delete": {other, func(ctx context.Context, l *Lima) error { return l.Delete(ctx, vm) }, false},
	} {
		t.Run(name, func(t *testing.T) {
			l, _, stubs := stubLima(t)
			waits := 0
			l.Reporter = &msg.Fake{OnStatus: func(m msg.M) {
				if m.ID() == "instance_waiting" {
					waits++
				}
			}}
			stubs.VM(t, vm, "Stopped")
			instanceFiles(t, l, vm, "lima.yaml", "disk", "stub-instance")
			release, err := instanceLock{l, c.held}.hold(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
			defer cancel()
			if c.wait {
				if err := c.do(ctx, l); !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("held: %v", err)
				}
				if !instanceDir(l.Dirs.LimaVM(vm)).hasDisk() {
					t.Error("held, but its folder changed")
				}
				release()
			}
			if err := c.do(t.Context(), l); err != nil {
				t.Errorf("free: %v", err)
			}
			if instanceDir(l.Dirs.LimaVM(vm)).there() {
				t.Error("free, but its folder stayed")
			}
			if !c.wait {
				release()
			}
			// Shown while it waited, and never once the lock was free.
			if want := map[bool]int{true: 1}[c.wait]; waits != want {
				t.Errorf("showed %d waits, want %d", waits, want)
			}
			if left, _ := filepath.Glob(paths.InstanceLock(l.Dirs, "*")); len(left) > 0 {
				t.Errorf("left %q", left)
			}
		})
	}
}

// A start waits for a limactl that has the VM's lock, an edit of its
// config that a killed devvm left running, before it reads the config.
func TestStartWaitsForInstanceLock(t *testing.T) {
	l, f, _ := testLima(t, "darwin")
	const vm = "devvm-p-0123456789abcd"
	f.out["limactl list --json"] = `{"name":"` + vm + `","status":"Running"}`
	release, err := instanceLock{l, vm}.hold(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if err := l.Start(ctx, vm, backend.Want{}, backend.Confinement{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("held: %v", err)
	}
	release()
	if err := l.Start(t.Context(), vm, backend.Want{}, backend.Confinement{}); err != nil {
		t.Errorf("free: %v", err)
	}
}

// A command that has the lock keeps it once this devvm lets go of its own,
// as what a limactl leaves running does, and the lock's file stays for it.
func TestInstanceLockRunsOn(t *testing.T) {
	l, _, _ := stubLima(t)
	k := instanceLock{l, "devvm-p-0123456789abcd"}
	cmd := exec.CommandContext(t.Context(), "sleep", "60")
	release, err := k.hold(t.Context(), cmd)
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	release()
	if held, err := platform.LockHeld(paths.InstanceLock(l.Dirs, k.vm)); err != nil || !held {
		t.Errorf("its command runs on: held %v, %v", held, err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if err := k.settle(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("settled while its command runs: %v", err)
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	if err := k.settle(t.Context()); err != nil {
		t.Errorf("once its command ended: %v", err)
	}
}

// A limactl rename that an older devvm's end cut short, wherever it was,
// leaves an instance that Inspect says is partial, and Rename makes one
// whole instance of the two. Two that each have a disk are left alone.
func TestStubRenameHalves(t *testing.T) {
	const vm = "devvm-p-0123456789abcd"
	aside, _ := vmname.VM(vm).Aside()
	// In the order limactl moves them.
	files := []string{"cidata.iso", "disk", "lima.yaml", "ssh.config"}
	for moved := range len(files) + 1 {
		for _, back := range []bool{false, true} {
			l, _, stubs := stubLima(t)
			stubs.VM(t, vm, "Stopped")
			stubs.VM(t, aside.String(), "Broken")
			from, to := vmname.VM(vm), aside
			if back {
				from, to = to, from
			}
			instanceFiles(t, l, to, files[:moved]...)
			instanceFiles(t, l, from, files[moved:]...)
			in, err := l.Inspect(t.Context(), aside)
			if err != nil {
				t.Fatal(err)
			}
			// Whole once it has its disk and its config: the rest is Lima's
			// to write again.
			if whole := !back && moved >= 3 || back && moved <= 1; in.Partial == whole {
				t.Errorf("%d moved, back %v: partial %v", moved, back, in.Partial)
			}
			if !in.Partial {
				continue
			}
			if err := l.Rename(t.Context(), aside, vm); err != nil {
				t.Errorf("%d moved, back %v: %v", moved, back, err)
			}
			for _, f := range files {
				if _, err := os.Stat(filepath.Join(l.Dirs.LimaVM(vm), f)); err != nil {
					t.Errorf("%d moved, back %v: %v", moved, back, err)
				}
			}
			if _, err := os.Stat(l.Dirs.LimaVM(aside)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("%d moved, back %v: %s: %v", moved, back, aside, err)
			}
		}
	}

	l, _, stubs := stubLima(t)
	stubs.VM(t, vm, "Stopped")
	stubs.VM(t, aside.String(), "Broken")
	instanceFiles(t, l, vm, "disk", "lima.yaml")
	instanceFiles(t, l, aside, "disk")
	if err := l.Rename(t.Context(), aside, vm); msg.IDOf(err) != "rename_failed" {
		t.Errorf("two disks: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(l.Dirs.LimaVM(aside), "disk")); err != nil || len(b) == 0 {
		t.Errorf("two disks: %q, %v", b, err)
	}
}

// An instance without its lima.yaml, which limactl delete refuses, is
// deleted all the same.
func TestStubDeletePartial(t *testing.T) {
	l, _, stubs := stubLima(t)
	const vm = "devvm-p-0123456789abcd"
	stubs.VM(t, vm, "Broken")
	instanceFiles(t, l, vm, "disk")
	if err := l.Delete(t.Context(), vm); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(l.Dirs.LimaVM(vm)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("its folder: %v", err)
	}
	if slices.ContainsFunc(stubs.Calls(t), func(c string) bool { return strings.HasPrefix(c, "limactl delete") }) {
		t.Errorf("limactl deleted it: %q", stubs.Calls(t))
	}
}
