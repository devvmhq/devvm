package lima

import (
	"context"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/exectest"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/vmname"
)

// downloadsMount is the mount of testDownloads' folder in Lima's config.
const downloadsMount = `{"location":"/d/downloads/x","mountPoint":"` + backend.DownloadsAt + `","writable":false}`

// testDownloads are a build's downloads from the folder /d/downloads/x, and
// how many times they were taken back.
func testDownloads() (*backend.Downloads, *int) {
	n := new(int)
	return &backend.Downloads{Dir: "/d/downloads/x", Take: func(r io.Reader) error {
		*n++
		_, err := io.Copy(io.Discard, r)
		return err
	}}, n
}

// at is the first of calls that begins with prefix and holds has, or -1.
func at(calls []string, prefix, has string) int {
	return slices.IndexFunc(calls, func(c string) bool { return strings.HasPrefix(c, prefix) && strings.Contains(c, has) })
}

// diskOnceMade writes inst's disk once limactl makes it, as Lima does.
func diskOnceMade(t *testing.T, l *Lima, f *fakeRunner, inst vmname.VM) {
	t.Helper()
	do := f.do
	f.do = func(c call) {
		do(c)
		if strings.HasPrefix(c.line(), "limactl create") || strings.HasPrefix(c.line(), "limactl clone") {
			writeTestFile(t, l.disk(inst), "qcow2")
		}
	}
}

// A legacy image's build VM mounts the build's downloads read-only, and
// nothing else, waits for them before its first step and gives back what it
// fetched after its last, and the image's config names no mount once it's
// built. Its steps are counted. With nothing cached it mounts nothing.
func TestBuildImageDownloads(t *testing.T) {
	for _, layer := range []bool{false, true} {
		parent := ""
		if layer {
			parent = "Stopped"
		}
		l, f := buildLima(t, "linux", parent)
		total := 0
		l.Reporter = &msg.Fake{OnSteps: func(n int) { total = n }}
		key, spec, making := baseKey, baseSpec(t, l), "limactl create "
		if layer {
			key, making = layerKey, "limactl clone "
			spec = backend.ImageSpec{Image: "foo", Key: layerKey, Parent: baseKey, Net: backend.NetInternet, Recipe: image.Recipe{Steps: spec.Recipe.Steps}}
		}
		inst := vmname.VM(vmname.ImagePrefix + key)
		diskOnceMade(t, l, f, inst)
		d, took := testDownloads()
		spec.Downloads = d
		if _, err := l.BuildImage(t.Context(), spec); err != nil {
			t.Fatal(err)
		}
		calls := f.lines()
		order := []int{
			at(calls, making, " --set .mounts = ["+downloadsMount+"]"), at(calls, "limactl shell", "mountpoint"),
			at(calls, "limactl shell", " bash -s"), at(calls, "limactl shell", "'tar' '-c' '-C' '"+backend.DownloadsDir+"' 'used' 'out'"),
			at(calls, "limactl shell", "/etc/fstab > "), at(calls, "limactl stop "+inst.String(), ""),
			at(calls, "limactl edit --tty=false "+inst.String(), " --set .mounts = []"),
		}
		if order[0] < 0 || !slices.IsSorted(order) || *took != 1 {
			t.Errorf("layer %v: took %d times, in the order %d:\n%s", layer, *took, order, strings.Join(calls, "\n"))
		}
		if total != f.labelled {
			t.Errorf("layer %v: counted %d steps, ran %d", layer, total, f.labelled)
		}
	}
	l, f := buildLima(t, "linux", "")
	spec := baseSpec(t, l)
	d, took := testDownloads()
	d.Dir, spec.Downloads = "", d
	diskOnceMade(t, l, f, vmname.ImagePrefix+baseKey)
	if _, err := l.BuildImage(t.Context(), spec); err != nil || *took != 1 {
		t.Errorf("nothing cached: %v, took %d times", err, *took)
	}
	if calls := f.lines(); at(calls, "limactl", "mounts") >= 0 || at(calls, "limactl shell", "mountpoint -q \"$at\"; do") >= 0 {
		t.Errorf("nothing cached:\n%s", strings.Join(calls, "\n"))
	}
}

// A slim layer's build VM mounts them beside its own disks, and nothing of
// them is there for its pack. The VM is deleted, so its config keeps them.
func TestBuildSlimLayerDownloads(t *testing.T) {
	sandboxed(t, "linux")
	l, stubs := slimStub(t, "linux")
	var totals []int
	l.Reporter = &msg.Fake{OnSteps: func(n int) { totals = append(totals, n) }}
	rec := &stubRecorder{}
	l.Runner = rec
	const inst = vmname.VM(vmname.ImagePrefix + layerKey)
	d, took := testDownloads()
	spec := slimLayerSpec(t, l)
	spec.Downloads = d
	if _, err := l.BuildImage(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	calls := stubCalls(t, stubs)
	if c := cloneOf(t, calls, inst); !strings.Contains(c, " --set .mounts = ["+downloadsMount+"]") || !idSetRE.MatchString(c) {
		t.Errorf("the clone: %s", c)
	}
	closed, packed := at(calls, "", "/etc/fstab > "), at(calls, "limactl shell", "'pack-layer'")
	if *took != 1 || closed < 0 || packed < closed {
		t.Errorf("took %d times, out at %d, packed at %d", *took, closed, packed)
	}
	if at(calls, "limactl edit", ".mounts = []") >= 0 {
		t.Error("edited a VM that's deleted")
	}
	if len(totals) != 1 || totals[0] != rec.labelled+1 {
		t.Errorf("counted %v steps, ran %d and the pack", totals, rec.labelled)
	}
}

// A failed build's VM, kept stopped for a look inside, names its share no
// more, on either layout and when it's the start that failed: the share
// goes with the build, and Lima would make its folder again.
func TestFailedBuildUnshared(t *testing.T) {
	const legacy, slim = vmname.VM(vmname.ImagePrefix + baseKey), vmname.VM(vmname.ImagePrefix + layerKey)
	unshared := func(name string, calls []string, inst vmname.VM) {
		t.Helper()
		stopped, edited := at(calls, "limactl stop", inst.String()), at(calls, "limactl edit --tty=false "+inst.String(), " --set .mounts = []")
		if edited < 0 || edited < stopped {
			t.Errorf("%s: stopped at %d, edited at %d:\n%s", name, stopped, edited, strings.Join(calls, "\n"))
		}
	}
	for _, fails := range []string{"limactl shell", "limactl start"} {
		l, f := buildLima(t, "linux", "")
		f.fail = []string{fails}
		spec := baseSpec(t, l)
		spec.Downloads, _ = testDownloads()
		if _, err := l.BuildImage(t.Context(), spec); err == nil {
			t.Fatalf("%s fails: no error", fails)
		}
		unshared(fails, f.lines(), legacy)
	}
	sandboxed(t, "linux")
	l, stubs := slimStub(t, "linux")
	stubs.Write(t, "shell-fails-on", "'pack-layer'")
	spec := slimLayerSpec(t, l)
	spec.Downloads, _ = testDownloads()
	if _, err := l.BuildImage(t.Context(), spec); err == nil {
		t.Fatal("the pack fails: no error")
	}
	unshared("a slim layer", stubCalls(t, stubs), slim)
}

// A tools build VM mounts them read-only beside its own folder, and gives
// back after its script what it fetched.
func TestBuildToolsDownloads(t *testing.T) {
	l, f := buildLima(t, "linux", "Stopped")
	spec := toolsSpec(t, t.TempDir())
	d, took := testDownloads()
	spec.Downloads = d
	if err := l.BuildTools(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	calls := f.lines()
	order := []int{
		at(calls, "limactl clone", `"writable":true,"9p":{"cache":"none"}},`+downloadsMount+"]"), at(calls, "limactl shell", "mountpoint"),
		at(calls, "limactl shell", " bash -s -- node"), at(calls, "limactl shell", "'tar' '-c'"), at(calls, "limactl delete", ""),
	}
	if order[0] < 0 || !slices.IsSorted(order) || *took != 1 {
		t.Errorf("took %d times, in the order %d:\n%s", *took, order, strings.Join(calls, "\n"))
	}
}

// The conversion of a --from image, which downloads crane, mounts them too,
// read-only, and gives back what it fetched before its VM goes.
func TestConvertDownloads(t *testing.T) {
	v := newConverting(t)
	d, took := testDownloads()
	v.downloads = d
	// The stub's build.sh writes no disk, so the conversion fails after it.
	if _, err := v.convert(t.Context()); err == nil {
		t.Fatal("a conversion with no disk: no error")
	}
	calls := v.f.lines()
	order := []int{
		at(calls, "limactl create", ","+downloadsMount+"]"), at(calls, "limactl shell", "mountpoint"),
		at(calls, "limactl shell", "build.sh"), at(calls, "limactl shell", "'tar' '-c'"), at(calls, "limactl delete", ""),
	}
	if order[0] < 0 || !slices.IsSorted(order) || *took != 1 {
		t.Errorf("took %d times, in the order %d:\n%s", *took, order, strings.Join(calls, "\n"))
	}
	v.cleanUp()
	v.gone()
}

// An interrupted build stops taking back what it made in moments, though a
// child of limactl shell's that says nothing holds its output open, as its
// ssh can: the long drain is only for a command that ended by itself.
func TestTakeDownloadsInterrupted(t *testing.T) {
	bin := t.TempDir()
	if err := exectest.WriteFile(filepath.Join(bin, "sudo"), []byte("#!/bin/sh\nprintf x\nsleep 8\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	l := loginShell(t, "export PATH='"+bin+"':\"$PATH\"\n")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var at time.Time
	d := &backend.Downloads{Take: func(r io.Reader) error {
		_, err := io.ReadFull(r, make([]byte, 1))
		at = time.Now()
		cancel()
		if err == nil {
			_, err = io.Copy(io.Discard, r)
		}
		return err
	}}
	err := backend.TakeDownloads(ctx, buildVM{l, "v"}, d)
	if took := time.Since(at); err == nil || took > 5*time.Second {
		t.Errorf("%v, %v after the interrupt", err, took)
	}
}

// What a build gives back is its tar alone, though its VM's login shell
// prints something first, as a layer's script or a --from image can have it
// do.
func TestTakeDownloadsPastProfile(t *testing.T) {
	bin := t.TempDir()
	if err := exectest.WriteFile(filepath.Join(bin, "sudo"), []byte("#!/bin/sh\necho \"$*\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	l := loginShell(t, "echo Welcome\nexport PATH='"+bin+"':\"$PATH\"\n")
	var took string
	d := &backend.Downloads{Take: func(r io.Reader) error { b, err := io.ReadAll(r); took = string(b); return err }}
	if err := backend.TakeDownloads(t.Context(), buildVM{l, "v"}, d); err != nil {
		t.Fatal(err)
	}
	if want := "tar -c -C " + backend.DownloadsDir + " used out\n"; took != want {
		t.Errorf("took %q, want %q", took, want)
	}
}
