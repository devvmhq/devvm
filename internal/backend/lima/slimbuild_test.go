package lima

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/skiptest"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/stubtest"
	"github.com/devvmhq/devvm/internal/vmname"
)

// stubRecorder runs commands on the stubs, as stubtest.ExecRunner does,
// counting those given a step and keeping each one's standard input.
type stubRecorder struct {
	stubtest.ExecRunner
	labelled int
	inputs   []string
	fail     string              // a limactl command that fails, run or not: edit
	before   func(args []string) // called with each command's arguments before it runs
}

func (r *stubRecorder) Run(ctx context.Context, step msg.M, cmd *exec.Cmd) error {
	if r.before != nil {
		r.before(cmd.Args)
	}
	if r.fail != "" && len(cmd.Args) > 1 && filepath.Base(cmd.Args[0]) == "limactl" && cmd.Args[1] == r.fail {
		return errors.New("limactl " + r.fail + " failed")
	}
	if step.ID() != "" {
		r.labelled++
	}
	if cmd.Stdin != nil {
		b, err := io.ReadAll(cmd.Stdin)
		if err != nil {
			return err
		}
		r.inputs = append(r.inputs, string(b))
		cmd.Stdin = bytes.NewReader(b)
	}
	return r.ExecRunner.Run(ctx, step, cmd)
}

// sandboxed skips a build's test as macOS (goos) runs it, confined in
// sandbox-exec, on a host that has none.
func sandboxed(t *testing.T, goos string) {
	t.Helper()
	if goos == "darwin" && runtime.GOOS != "darwin" {
		skiptest.Skip(t, skiptest.NotOS("darwin"), "a build confined as on macOS needs macOS's sandbox-exec")
	}
}

// Output runs cmd as Run's fail allows.
func (r *stubRecorder) Output(cmd *exec.Cmd) ([]byte, error) {
	if r.fail != "" && len(cmd.Args) > 1 && filepath.Base(cmd.Args[0]) == "limactl" && cmd.Args[1] == r.fail {
		return nil, errors.New("limactl " + r.fail + " failed")
	}
	return r.ExecRunner.Output(cmd)
}

// buildDiskSetRE is a clone's --set of a build VM's slim disks, with
// their names.
var buildDiskSetRE = regexp.MustCompile(`--set \.additionalDisks = \[\{"name":"(devvm-build-[0-9a-f]{8}-root)","format":false,"mount":false\},\{"name":"(devvm-build-[0-9a-f]{8}-mods)","format":false,"mount":false\}\]`)

// slimLayerSpec is the build of a slim layer, foo, on the stubs' slim
// base, booting its bundle: its script, then its pack, whose image is
// takes' of 5000 bytes.
func slimLayerSpec(t *testing.T, l *Lima) backend.ImageSpec {
	t.Helper()
	return backend.ImageSpec{
		Image: "foo", Key: layerKey, Parent: slimKey, Layout: state.SlimLayout, Net: backend.NetInternet,
		Kernel: backend.Kernel{Bundle: bundleKey}, Layer: takes(t, l, layerKey, layerBytes(layerKey, 5000), 0),
		Recipe: image.Recipe{Steps: []image.Step{
			{Name: "foo.sh", Data: []byte("echo foo\n")},
			backend.LayerPackStep([]byte("pack\n"), "foo", "20261128T000000Z"),
		}},
		Trust: backend.Trust{
			Add: backend.Script{Name: "ca.sh", Data: []byte("add\n")}, Remove: backend.Script{Name: "ca.sh", Data: []byte("rm\n")},
			Env: []byte("export CA=1; "),
		},
	}
}

// A slim layer builds in a clone of its base's image made a slim VM of
// its own: an ID and root and modules disks named for it, its disk grown
// to base's, on Linux an overlay of its base's raw disk; its disks made
// again from the base's root and the bundle its spec names before it
// starts. Its pack runs last, once the build's CAs are out, with its key
// as its one variable, and nothing runs in the VM after it. Once it's
// stopped, its image goes in the layer's file, and the VM goes with its
// disks. Its steps are counted.
func TestBuildSlimLayer(t *testing.T) {
	for _, goos := range []string{"darwin", "linux"} {
		t.Run(goos, func(t *testing.T) {
			sandboxed(t, goos)
			l, stubs := slimStub(t, goos)
			var totals []int
			l.Reporter = &msg.Fake{OnSteps: func(n int) { totals = append(totals, n) }}
			rec := &stubRecorder{}
			l.Runner = rec
			const inst = vmname.VM(vmname.ImagePrefix + layerKey)
			base := vmname.VM(vmname.ImagePrefix + slimKey)
			built, err := l.BuildImage(t.Context(), slimLayerSpec(t, l))
			if err != nil {
				t.Fatal(err)
			}
			if st := built.Stack; st == nil || st.Form != state.StackImage || len(st.Layers) != 1 || st.Own().Key != layerKey || st.Own().Size != 5000 {
				t.Errorf("its stack: %+v", built.Stack)
			}
			if b, err := os.ReadFile(l.Dirs.SlimLayers(layerKey)); err != nil || !bytes.Equal(b, layerBytes(layerKey, 5000)) {
				t.Errorf("its file: %d bytes, %v", len(b), err)
			}
			calls := stubCalls(t, stubs)
			clone := cloneOf(t, calls, inst)
			names := buildDiskSetRE.FindStringSubmatch(clone)
			if names == nil || !idSetRE.MatchString(clone) || !strings.Contains(clone, " --disk=100") {
				t.Fatalf("the clone: %s", clone)
			}
			want := []string{
				"limactl disk delete --tty=false --force " + names[1] + " " + names[2],
				"limactl disk import --tty=false " + names[1] + " " + l.Dirs.SlimRoot(slimKey),
				"limactl disk import --tty=false " + names[2] + " " + l.Dirs.KernelFile(bundleKey, paths.KernelModulesFile),
			}
			if goos == "linux" {
				if !slices.Contains(calls, "qemu-img create -q -f qcow2 -b "+l.disk(base)+" -F raw "+l.disk(inst)) {
					t.Errorf("no overlay of its base's disk: %q", calls)
				}
				want = []string{want[0], "qemu-img create", want[1][:strings.LastIndex(want[1], " ")], "qemu-img create", want[2][:strings.LastIndex(want[2], " ")]}
			}
			i := slices.IndexFunc(calls, func(c string) bool { return strings.HasPrefix(c, "limactl disk delete") })
			if i < 0 || i+len(want) > len(calls) {
				t.Fatalf("no disks made before its start: %q", calls)
			}
			for j, w := range want {
				if !strings.HasPrefix(calls[i+j], w) {
					t.Errorf("call %d: %q, want %q", i+j, calls[i+j], w)
				}
			}
			if !strings.HasPrefix(calls[i+len(want)], "limactl edit --tty=false "+inst.String()) ||
				!slices.Contains(calls, "limactl start --tty=false "+inst.String()) {
				t.Errorf("not started after its disks: %q", calls[i:])
			}
			tail := calls[len(calls)-3:]
			if !strings.HasPrefix(tail[0], "limactl stop") || tail[1] != "limactl delete -f "+inst.String() ||
				tail[2] != "limactl disk delete --tty=false --force "+names[1]+" "+names[2] {
				t.Errorf("after its build: %q", tail)
			}
			if shells := slices.DeleteFunc(slices.Clone(calls), func(c string) bool { return !strings.HasPrefix(c, "limactl shell ") }); !strings.HasSuffix(shells[len(shells)-1], "exec 'sudo' 'bash' '-s' '--' 'pack-layer' 'foo' '20261128T000000Z'") {
				t.Errorf("ran something after the pack: %q", shells)
			}
			for _, n := range names[1:] {
				if _, err := os.Lstat(slimDisks{l}.dir(n)); err == nil {
					t.Errorf("%s is still there", n)
				}
			}
			if _, err := l.inspect(t.Context(), inst); !errors.Is(err, backend.ErrNotFound) {
				t.Errorf("its build VM is still there: %v", err)
			}
			// The pack's input, which TakeLayer gives it, isn't a step's.
			var ex backend.Exports
			if want := []string{"add\n", string(ex.On().Data), "export CA=1; " + string(ex.Env()) + "echo foo\n", string(ex.Off().Data), "rm\n"}; !slices.Equal(rec.inputs, want) {
				t.Errorf("the scripts %q, want %q", rec.inputs, want)
			}
			// The pack shows a status, which isn't a command's.
			if len(totals) != 1 || totals[0] != rec.labelled+1 {
				t.Errorf("counted %v steps, ran %d and the pack", totals, rec.labelled)
			}
		})
	}
}

// slimLayerVM makes the stubs' slim layer's build VM as its build leaves
// it, cloned from the slim base and stopped, and returns its disks'
// names, which its start made.
func slimLayerVM(t *testing.T, l *Lima, stubs *stubtest.Stubs) (vmname.VM, []string) {
	t.Helper()
	const inst = vmname.VM(vmname.ImagePrefix + layerKey)
	base := vmname.VM(vmname.ImagePrefix + slimKey)
	in, err := l.inspect(t.Context(), base)
	if err != nil {
		t.Fatal(err)
	}
	if err := cloneLayer(t.Context(), l, slimLayerSpec(t, l), in, nil, inst); err != nil {
		t.Fatal(err)
	}
	if err := boot(t.Context(), &l.machines, inst, nil, backend.Kernel{Bundle: bundleKey}, backend.Confinement{}); err != nil {
		t.Fatal(err)
	}
	if err := l.Stop(t.Context(), inst); err != nil {
		t.Fatal(err)
	}
	names := buildDiskSetRE.FindStringSubmatch(cloneOf(t, stubCalls(t, stubs), inst))
	if names == nil {
		t.Fatal("no disks")
	}
	for _, n := range names[1:] {
		if _, err := os.Stat(slimDisks{l}.file(n)); err != nil {
			t.Fatal(err)
		}
	}
	return inst, names[1:]
}

// What the build VM's ~/.profile prints, which a layer's script can write,
// is never taken for the pack's: not text with no line break at its end,
// and not a line as the pack's own, with an image after it.
func TestBuildSlimLayerNoisyProfile(t *testing.T) {
	sandboxed(t, "darwin")
	for name, prints := range map[string]string{
		"text":          "welcome",
		"a forged pack": "devvm-layer " + layerKey + " 5000 9\n" + string(layerBytes(layerKey, 4000)),
	} {
		l, stubs := slimStub(t, "darwin")
		stubs.Write(t, "guest-profile", prints)
		built, err := l.BuildImage(t.Context(), slimLayerSpec(t, l))
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if own := built.Stack.Own(); own.Size != 5000 || own.Seed != 0 {
			t.Errorf("%s: its layer: %+v", name, own)
		}
		if b, err := os.ReadFile(l.Dirs.SlimLayers(layerKey)); err != nil || !bytes.Equal(b, layerBytes(layerKey, 5000)) {
			t.Errorf("%s: its file: %d bytes, %v", name, len(b), err)
		}
	}
}

// runCleanups is a run's cleanups, as the UI keeps them: each stays until
// its remove is called, and end runs those left, the last added first.
type runCleanups struct{ all []func(context.Context) }

// add is msg.Fake's OnCleanup.
func (r *runCleanups) add(c func(context.Context)) (remove func()) {
	at := len(r.all)
	r.all = append(r.all, c)
	return func() { r.all[at] = func(context.Context) {} }
}

func (r *runCleanups) end(ctx context.Context) {
	for _, c := range slices.Backward(r.all) {
		c(ctx)
	}
}

// A build's cleanup deletes the image's instance and files only under the
// image's lock (Hold), which it holds meanwhile: while another devvm that
// waited for the lock has it, or has built the image, what's there under
// those names is that devvm's, and stays, after an interrupt as after a
// failed clone whose own deletion failed. A failed clone's instance is
// otherwise gone before the build returns, while it still holds the lock
// itself, and the run's end then deletes nothing: a waiting devvm's build
// may have failed too by then and left its VM for inspection, with the
// lock free.
func TestUnfinishedCleanupHolds(t *testing.T) {
	const inst = vmname.VM(vmname.ImagePrefix + layerKey)
	for name, c := range map[string]struct{ interrupted, refused bool }{
		"interrupted":           {interrupted: true},
		"the deletion fails":    {refused: true},
		"the deletion succeeds": {},
	} {
		for _, free := range []bool{true, false} {
			l, stubs := slimStub(t, "darwin")
			var cleanups runCleanups
			l.Reporter = &msg.Fake{Interrupt: c.interrupted, OnCleanup: cleanups.add}
			stubs.Touch(t, "clone-fails")
			if c.refused {
				stubs.Touch(t, "delete-refused")
			}
			released := false
			spec := slimLayerSpec(t, l)
			spec.Hold = func(ctx context.Context) (func(), bool) {
				return func() {
					released = true
					if _, err := l.inspect(ctx, inst); !errors.Is(err, backend.ErrNotFound) {
						t.Errorf("the lock let go before the instance went: %v", err)
					}
				}, free
			}
			if _, err := l.BuildImage(t.Context(), spec); msg.IDOf(err) != "vm_create_failed" {
				t.Fatalf("BuildImage: %v", err)
			}
			own := c.interrupted || c.refused // its own instance is still there
			if _, err := l.inspect(t.Context(), inst); errors.Is(err, backend.ErrNotFound) == own {
				t.Errorf("%s: the failed clone's instance as the build returns: %v", name, err)
			}
			if c.refused {
				if err := os.Remove(stubs.Path("delete-refused")); err != nil {
					t.Fatal(err)
				}
			}
			stubs.VM(t, inst.String(), "Stopped") // its own, or one of a devvm that waited
			writeTestFile(t, l.Dirs.SlimLayers(layerKey), "layers")
			cleanups.end(t.Context())
			_, err := l.inspect(t.Context(), inst)
			want := own && free
			if gone := errors.Is(err, backend.ErrNotFound); gone != want || exists(l.Dirs.SlimLayers(layerKey)) == want || released != want {
				t.Errorf("%s, the lock free %v: its instance gone %v, released %v", name, free, gone, released)
			}
		}
	}
}

// deleteGroups are the process groups its deletes ran in: whether each had
// one of its own, which a Ctrl+C in the terminal doesn't reach.
type deleteGroups struct {
	stubtest.ExecRunner
	own []bool
}

func (r *deleteGroups) Run(ctx context.Context, step msg.M, cmd *exec.Cmd) error {
	if len(cmd.Args) > 1 && cmd.Args[1] == "delete" {
		r.own = append(r.own, cmd.SysProcAttr != nil && cmd.SysProcAttr.Setpgid)
	}
	return r.ExecRunner.Run(ctx, step, cmd)
}

// Whatever makes an image's instance, a clone or a create that fails leaves
// none once the build returns, still holding the image's lock, and a Ctrl+C
// can't end the deletion part-way, as Lima refuses to delete an instance
// whose config is gone.
func TestFailedMakeLeavesNone(t *testing.T) {
	const parent = "cccccccccccc" // a legacy base
	for name, c := range map[string]struct {
		fails string
		make  func(t *testing.T, l *Lima, stubs *stubtest.Stubs) error
	}{
		"a slim layer": {"clone-fails", func(t *testing.T, l *Lima, _ *stubtest.Stubs) error {
			_, err := l.BuildImage(t.Context(), slimLayerSpec(t, l))
			return err
		}},
		"a legacy layer": {"clone-fails", func(t *testing.T, l *Lima, stubs *stubtest.Stubs) error {
			stubs.VM(t, vmname.ImagePrefix+parent, "Stopped")
			_, err := l.BuildImage(t.Context(), backend.ImageSpec{Image: "foo", Key: layerKey, Parent: parent, Net: backend.NetInternet})
			return err
		}},
		"base": {"create-fails", func(t *testing.T, l *Lima, _ *stubtest.Stubs) error {
			spec := baseSpec(t, l)
			spec.Key = layerKey
			_, err := l.BuildImage(t.Context(), spec)
			return err
		}},
		"a downloaded base": {"create-fails", func(t *testing.T, l *Lima, _ *stubtest.Stubs) error {
			spec := slimSpec(t, l)
			spec.Key = layerKey
			template := filepath.Join(t.TempDir(), "template.raw")
			writeTestFile(t, template, strings.Repeat("\x00", 64<<10))
			return l.ImportBase(t.Context(), spec, backend.SlimFiles{Template: template, Kernel: "/d/kernel", Initrd: "/d/initrd", Key: layerKey, Root: rootKey})
		}},
	} {
		t.Run(name, func(t *testing.T) {
			l, stubs := slimStub(t, "darwin")
			l.Memory = func() (uint64, error) { return 16 * gib, nil }
			l.CPUs = func() int { return 8 }
			deletes := &deleteGroups{}
			l.Runner = deletes
			stubs.Touch(t, c.fails)
			if err := c.make(t, l, stubs); msg.IDOf(err) != "vm_create_failed" {
				t.Fatalf("got %v", err)
			}
			if _, err := l.inspect(t.Context(), vmname.ImagePrefix+layerKey); !errors.Is(err, backend.ErrNotFound) {
				t.Errorf("its instance: %v", err)
			}
			if !slices.Equal(deletes.own, []bool{true}) {
				t.Errorf("its deletes, each in a process group of its own: %v", deletes.own)
			}
		})
	}
}

// A layer whose pack finds files it can't keep says so, and one whose pack
// fails any other way is its script's failure: each keeps its build VM,
// stopped, for inspection, and no file of the layer's. The next build's
// deletion of it deletes the VM's disks too, their first bytes zeroed.
func TestSlimLayerPackFails(t *testing.T) {
	sandboxed(t, "darwin")
	for touch, want := range map[string]string{"layer-flags": "layer_file_flags", "shell-fails-on": "script_failed"} {
		l, stubs := slimStub(t, "darwin")
		stubs.Write(t, touch, "'pack-layer'")
		const inst = vmname.VM(vmname.ImagePrefix + layerKey)
		if _, err := l.BuildImage(t.Context(), slimLayerSpec(t, l)); msg.IDOf(err) != want {
			t.Errorf("%s: %v, want %s", touch, err, want)
		}
		in, err := l.inspect(t.Context(), inst)
		if err != nil || in.Status != "Stopped" || len(slimNamed(in)) != 2 || exists(l.Dirs.SlimLayers(layerKey)) {
			t.Errorf("%s: its build VM %+v, %v", touch, in, err)
		}
		names := slimNamed(in)
		for _, n := range names {
			if err := os.WriteFile(slimDisks{l}.file(n), qcow2Head(), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		stubs.Reset(t)
		if err := l.DeleteImage(t.Context(), layerKey); err != nil {
			t.Fatal(err)
		}
		if got, want := stubCalls(t, stubs), []string{
			"limactl delete -f " + inst.String(), "limactl disk delete --tty=false --force " + names[0] + " " + names[1],
		}; !slices.Equal(got, want) {
			t.Errorf("%s: DeleteImage: %q, want %q", touch, got, want)
		}
	}
}

// A layer on another builds in a VM that boots its parent's stack: a clone
// of base's image, the parent's layers on its kernel's command line and
// its file as a third disk, which goes with the VM. Its image is put on
// the parent's in the new layer's file, and its steps are counted on each
// host, whichever form the file has.
func TestBuildSlimLayerOnLayer(t *testing.T) {
	for _, goos := range []string{"darwin", "linux"} {
		t.Run(goos, func(t *testing.T) {
			sandboxed(t, goos)
			l, stubs := slimStub(t, goos)
			one := stackLayer(t, l, "foo", layerKey, slimKey, layerBytes(layerKey, 5000), 0)
			stubs.Reset(t)
			var totals []int
			l.Reporter = &msg.Fake{OnSteps: func(n int) { totals = append(totals, n) }}
			rec := &stubRecorder{}
			l.Runner = rec
			built, err := l.BuildImage(t.Context(), layerOn(t, l, "foo+bar", topKey, layerKey, layerBytes(topKey, 6000), 9))
			if err != nil {
				t.Fatal(err)
			}
			if st := built.Stack; st == nil || len(st.Layers) != 2 || st.Layers[0] != one.Layers[0] || st.Own().Offset != 1<<20 || st.Own().Seed != 9 {
				t.Errorf("its stack: %+v", built.Stack)
			}
			calls := stubCalls(t, stubs)
			clone := cloneOf(t, calls, vmname.VM(vmname.ImagePrefix+topKey))
			if !strings.Contains(clone, vmname.ImagePrefix+slimKey+" ") || !strings.Contains(clone, " devvm.layers="+one.Cmdline()+`"`) || !strings.Contains(clone, `-layers","format":false`) {
				t.Errorf("the clone: %s", clone)
			}
			if goos == "darwin" && !slices.ContainsFunc(calls, func(c string) bool {
				return strings.HasPrefix(c, "limactl disk import ") && strings.HasSuffix(c, "-layers "+l.Dirs.SlimLayers(layerKey))
			}) {
				t.Errorf("its parent's layers aren't its disk: %q", calls)
			}
			if left, _ := os.ReadDir(disksDir(l.Dirs.Lima)); len(left) != 0 {
				t.Errorf("left %d disks", len(left))
			}
			// The layer's own step shows a status, which isn't a command's.
			if len(totals) != 1 || totals[0] != rec.labelled+2 {
				t.Errorf("counted %v steps, ran %d and the pack and the stack", totals, rec.labelled)
			}
		})
	}
}

// A layer isn't built on one whose file is gone, nor on one that devvm
// 0.2.1 built, whose image is an instance, which no key of today's names.
func TestSlimLayerParentMissing(t *testing.T) {
	l, stubs := slimStub(t, "darwin")
	st := stackLayer(t, l, "foo", layerKey, slimKey, layerBytes(layerKey, 5000), 0)
	if err := os.Remove(l.Dirs.SlimLayers(layerKey)); err != nil {
		t.Fatal(err)
	}
	spec := layerOn(t, l, "foo+bar", topKey, layerKey, layerBytes(topKey, 5000), 0)
	if _, err := l.BuildImage(t.Context(), spec); msg.NamesOf(err) != "image_missing key="+layerKey {
		t.Errorf("a file that's gone: %v", msg.NamesOf(err))
	}
	if err := state.WriteImage(l.Dirs, layerKey, state.Image{Name: "foo", Chain: "base=" + slimKey + " foo=" + st.Own().Key, Layout: state.SlimLayout}); err != nil {
		t.Fatal(err)
	}
	stubs.VM(t, vmname.ImagePrefix+layerKey, "Stopped")
	if _, err := l.BuildImage(t.Context(), spec); err == nil || !strings.Contains(err.Error(), "can be stacked on") {
		t.Errorf("devvm 0.2.1's: %v", err)
	}
}

// A build interrupted while its VM runs: deleting what it left stops it
// first on macOS, as a slim VM is stopped, zeroes its copies' first bytes
// and deletes its disks after it.
func TestSlimBuildLeftover(t *testing.T) {
	l, stubs := slimStub(t, "darwin")
	inst, names := slimLayerVM(t, l, stubs)
	stubs.VM(t, inst.String(), "Running")
	for _, n := range names {
		if err := os.WriteFile(slimDisks{l}.file(n), qcow2Head(), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// What Lima's delete would parse, as it runs.
	parsed := 0
	l.Runner = &stubRecorder{before: func(args []string) {
		if len(args) > 1 && filepath.Base(args[0]) == "limactl" && args[1] == "delete" {
			for _, n := range names {
				if b, _ := os.ReadFile(slimDisks{l}.file(n)); bytes.Contains(b, qcow2Head()) {
					parsed++
				}
			}
		}
	}}
	stubs.Reset(t)
	l.unfinished(t.Context(), inst)
	got := stubCalls(t, stubs)
	if len(got) != 3 || !strings.HasPrefix(got[0], "limactl stop ") || got[1] != "limactl delete -f "+inst.String() ||
		got[2] != "limactl disk delete --tty=false --force "+names[0]+" "+names[1] {
		t.Errorf("calls %q", got)
	}
	if parsed > 0 {
		t.Errorf("Lima's delete would parse %d headers the VM wrote", parsed)
	}
	for _, n := range names {
		if _, err := os.Lstat(slimDisks{l}.dir(n)); err == nil {
			t.Errorf("%s is still there", n)
		}
	}
}

// A build VM that Lima can't say anything of isn't deleted, as devvm
// can't stop it as a slim VM or zero its disks first.
func TestSlimBuildDeleteUnlisted(t *testing.T) {
	l, stubs := slimStub(t, "darwin")
	inst, _ := slimLayerVM(t, l, stubs)
	l.Runner = &stubRecorder{fail: "list"}
	stubs.Reset(t)
	if err := l.delete(t.Context(), inst); err == nil {
		t.Error("deleted with no list")
	}
	if got := stubCalls(t, stubs); slices.ContainsFunc(got, func(c string) bool { return strings.HasPrefix(c, "limactl delete") }) {
		t.Errorf("ran %q", got)
	}
}

// A slim layer's build whose step fails stops its VM as a slim VM is
// stopped on macOS: with --force when its stop fails, as a header the VM
// wrote may hold Lima's stop.
func TestSlimLayerFailedStops(t *testing.T) {
	sandboxed(t, "darwin")
	l, stubs := slimStub(t, "darwin")
	l.Runner = &stubRecorder{fail: "shell"}
	stubs.Touch(t, "stop-fails")
	if _, err := l.BuildImage(t.Context(), slimLayerSpec(t, l)); err == nil {
		t.Fatal("a failed step passed")
	}
	if got := stubCalls(t, stubs); !slices.Contains(got, "limactl stop --force "+vmname.ImagePrefix+layerKey) {
		t.Errorf("not forced: %q", got)
	}
}

// A slim layer isn't built on a legacy image, which boots no slim base.
func TestSlimLayerOnLegacy(t *testing.T) {
	l, stubs := slimStub(t, "darwin")
	const legacy = "fedcba987654"
	stubs.VM(t, "devvm-img-"+legacy, "Stopped")
	spec := slimLayerSpec(t, l)
	spec.Parent = legacy
	if _, err := l.BuildImage(t.Context(), spec); err == nil || !strings.Contains(err.Error(), "isn't a slim image") {
		t.Errorf("got %v", err)
	}
}

// A layer that devvm 0.2.1 built is an instance, as its build VM was left,
// with a record that names no stack: on Linux its disk is devvm's overlay
// of its base's, and a VM made from it has an overlay of that, with qcow2
// as its backing format, starts with two disks and no layers, and keeps
// both images; a qcow2 image disk backed by anything but an image's disk
// is refused.
func TestOldLayerOverlays(t *testing.T) {
	l, stubs := slimStub(t, "linux")
	ctx := t.Context()
	base := vmname.VM(vmname.ImagePrefix + slimKey)
	inst, _ := slimLayerVM(t, l, stubs)
	if err := l.edit(ctx, inst, "--set", ".additionalDisks = []"); err != nil {
		t.Fatal(err)
	}
	if err := state.WriteImage(l.Dirs, layerKey, state.Image{Name: "foo", Chain: "base=" + slimKey + " foo=" + layerKey, Layout: state.SlimLayout}); err != nil {
		t.Fatal(err)
	}
	stubs.Write(t, "backing-"+inst.String(), l.disk(base))
	stubs.Reset(t)
	if err := l.CreateVM(ctx, layerKey, slimVMSpec(slimVMName)); err != nil {
		t.Fatal(err)
	}
	if got := stubCalls(t, stubs); !slices.Contains(got, "qemu-img create -q -f qcow2 -b "+l.disk(inst)+" -F qcow2 "+l.disk(slimVMName)) {
		t.Errorf("no qcow2 overlay: %q", got)
	}
	if err := l.Start(ctx, slimVMName, backend.Want{}, backend.Confinement{}); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if in, err := l.inspect(ctx, slimVMName); err != nil || layersOf(in) != "" || len(slimNamed(in)) != 2 {
		t.Errorf("its layers %q, its disks %v, %v", layersOf(in), slimNamed(in), err)
	}
	line, err := os.ReadFile(filepath.Join(l.Dirs.LimaVM(slimVMName), "kernel.cmdline"))
	if err != nil || !strings.HasSuffix(string(line), " devvm.image="+slimKey) {
		t.Errorf("Lima boots %q, %v; want base's line, with no layers", line, err)
	}
	if got, want := msg.NamesOf(l.DeleteImage(ctx, layerKey)), "image_in_use key="+layerKey+" vms="+slimVMName.String(); got != want {
		t.Errorf("the layer under its VM: %q, want %q", got, want)
	}
	// The layer's image and the VM boot the base's root, as on macOS.
	err = l.DeleteImage(ctx, slimKey)
	if got := msg.NamesOf(err); got != "base_in_use key="+slimKey+" vms="+slimVMName.String() {
		t.Errorf("the base under a layer: %q", got)
	}
	stubs.Write(t, "backing-"+inst.String(), "/etc/shadow")
	if err := l.CreateVM(ctx, layerKey, slimVMSpec("devvm-q-0123456789abce")); err == nil || !strings.Contains(err.Error(), "not a slim base's raw disk") {
		t.Errorf("an overlay of anything else: %v", err)
	}
}

// On a base that devvm 0.2.1 made, whose config leaves systemd's ssh
// sockets on, a layer's build VM and a shared tool's boot with them off,
// as Lima would reach neither VM on an Intel Mac otherwise.
func TestBuildsTurnSSHSocketsOff(t *testing.T) {
	const off = " systemd.ssh_auto=no"
	for name, build := range map[vmname.VM]func(t *testing.T, l *Lima) error{
		vmname.ImagePrefix + layerKey: func(t *testing.T, l *Lima) error {
			t.Helper()
			_, err := l.BuildImage(t.Context(), slimLayerSpec(t, l))
			return err
		},
		ToolsVM: func(t *testing.T, l *Lima) error {
			t.Helper()
			spec := toolsSpec(t, t.TempDir())
			spec.Base, spec.Kernel = slimKey, backend.Kernel{Bundle: bundleKey}
			return l.BuildTools(t.Context(), spec)
		},
	} {
		t.Run(name.String(), func(t *testing.T) {
			sandboxed(t, runtime.GOOS)
			l, _ := slimStub(t, runtime.GOOS)
			base := vmname.VM(vmname.ImagePrefix + slimKey)
			in, err := l.inspect(t.Context(), base)
			if err != nil {
				t.Fatal(err)
			}
			line := strings.Replace(in.Config.Images[0].Kernel.Cmdline, off, "", 1)
			if err := l.edit(t.Context(), base, "--set", ".images[0].kernel.cmdline = "+yqJSON(line)); err != nil {
				t.Fatal(err)
			}
			var boots []string
			l.Runner = &stubRecorder{before: func(args []string) {
				if slices.Contains(args, "start") && slices.Contains(args, name.String()) {
					b, _ := os.ReadFile(filepath.Join(l.Dirs.LimaVM(name), "kernel.cmdline"))
					boots = append(boots, string(b))
				}
			}}
			if err := build(t, l); err != nil {
				t.Fatal(err)
			}
			if len(boots) != 1 || boots[0] != line+off {
				t.Errorf("Lima boots %q, want %q", boots, line+off)
			}
		})
	}
}

// A shared tool builds in a slim build VM of a slim base: an ID and disks
// of its own, base's disk, on Linux an overlay of the base's, its disks
// made from the kernel its spec names before it starts; it's stopped
// before its deletion, which deletes its disks too. Its steps are
// counted.
func TestBuildToolsSlim(t *testing.T) {
	for _, goos := range []string{"darwin", "linux"} {
		t.Run(goos, func(t *testing.T) {
			sandboxed(t, goos)
			l, stubs := slimStub(t, goos)
			var totals []int
			l.Reporter = &msg.Fake{OnSteps: func(n int) { totals = append(totals, n) }}
			rec := &stubRecorder{}
			l.Runner = rec
			spec := toolsSpec(t, t.TempDir())
			spec.Base, spec.Kernel = slimKey, backend.Kernel{Bundle: bundleKey}
			if err := l.BuildTools(t.Context(), spec); err != nil {
				t.Fatal(err)
			}
			calls := stubCalls(t, stubs)
			clone := cloneOf(t, calls, ToolsVM)
			names := buildDiskSetRE.FindStringSubmatch(clone)
			if names == nil || !idSetRE.MatchString(clone) || !strings.Contains(clone, " --disk=100") {
				t.Fatalf("the clone: %s", clone)
			}
			if !slices.Contains(calls, "limactl disk import --tty=false "+names[2]+" "+l.Dirs.KernelFile(bundleKey, paths.KernelModulesFile)) &&
				goos == "darwin" {
				t.Errorf("its modules aren't its kernel's: %q", calls)
			}
			if goos == "linux" && !slices.Contains(calls, "qemu-img create -q -f qcow2 -b "+l.disk(vmname.VM(vmname.ImagePrefix+slimKey))+" -F raw "+l.disk(ToolsVM)) {
				t.Errorf("no overlay of the base's disk: %q", calls)
			}
			tail := calls[len(calls)-3:]
			if !strings.HasPrefix(tail[0], "limactl stop") || tail[1] != "limactl delete -f "+ToolsVM.String() ||
				tail[2] != "limactl disk delete --tty=false --force "+names[1]+" "+names[2] {
				t.Errorf("after its build: %q", tail)
			}
			for _, n := range names[1:] {
				if _, err := os.Lstat(slimDisks{l}.dir(n)); err == nil {
					t.Errorf("%s is still there", n)
				}
			}
			if len(totals) != 1 || totals[0] != rec.labelled {
				t.Errorf("counted %v steps, ran %d", totals, rec.labelled)
			}
		})
	}
	// A slim base's build without a kernel, or a legacy one's with one, is
	// refused before anything is made.
	l, stubs := slimStub(t, "linux")
	stubs.VM(t, "devvm-img-fedcba987654", "Stopped")
	for base, k := range map[string]backend.Kernel{slimKey: {}, "fedcba987654": {Bundle: bundleKey}} {
		spec := toolsSpec(t, t.TempDir())
		spec.Base, spec.Kernel = base, k
		stubs.Reset(t)
		if err := l.BuildTools(t.Context(), spec); err == nil || slices.ContainsFunc(stubCalls(t, stubs), func(c string) bool { return strings.HasPrefix(c, "limactl clone") }) {
			t.Errorf("%s booting %+v: %v", base, k, err)
		}
	}
}
