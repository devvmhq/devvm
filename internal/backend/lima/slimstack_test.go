package lima

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/platform"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/stubtest"
	"github.com/devvmhq/devvm/internal/vmname"
)

// topKey is a layer on the tests' layer, and sideKey another on it.
const (
	topKey  = "cccccccccccc"
	sideKey = "dddddddddddd"
)

// layerBytes is the made-up image of the layer with key, of n bytes behind
// a zero head.
func layerBytes(key string, n int) []byte {
	return append(make([]byte, backend.DiskHeadLen), bytes.Repeat([]byte(key), n/len(key)+1)[:n-backend.DiskHeadLen]...)
}

// takes is a slim layer's Take that keeps data as the layer with key's
// image, once it has read the pack's stream.
func takes(t *testing.T, l *Lima, key string, data []byte, seed int64) *backend.Layer {
	t.Helper()
	return &backend.Layer{Take: func(r io.Reader) (backend.LayerImage, error) {
		if _, err := io.Copy(io.Discard, r); err != nil {
			return backend.LayerImage{}, err
		}
		file := filepath.Join(l.Dirs.Image(key), "layer.part")
		writeTestFile(t, file, string(data))
		sum := sha256.Sum256(data)
		return backend.LayerImage{File: file, Size: int64(len(data)), SHA256: hex.EncodeToString(sum[:]), Seed: seed}, nil
	}}
}

// layerOn is the build of the slim layer name, with key, on the image
// parent, whose image is data with seed bytes of Docker data.
func layerOn(t *testing.T, l *Lima, name, key, parent string, data []byte, seed int64) backend.ImageSpec {
	t.Helper()
	spec := slimLayerSpec(t, l)
	spec.Image, spec.Key, spec.Parent, spec.Layer = name, key, parent, takes(t, l, key, data, seed)
	return spec
}

// stackLayer puts a layer's image in its file as its build does, and
// writes its record, as devvm does once the build is done: no build VM.
func stackLayer(t *testing.T, l *Lima, name, key, parent string, data []byte, seed int64) *state.LayerStack {
	t.Helper()
	_, below, err := slimStacks{l}.on(parent)
	if err != nil {
		t.Fatal(err)
	}
	img, err := takes(t, l, key, data, seed).Take(strings.NewReader(""))
	if err != nil {
		t.Fatal(err)
	}
	st, err := slimStacks{l}.add(t.Context(), key, img, below)
	if err != nil {
		t.Fatal(err)
	}
	recordLayer(t, l, name, key, st)
	return st
}

// recordLayer writes the record of the slim layer name, with key, whose
// stack is st.
func recordLayer(t *testing.T, l *Lima, name, key string, st *state.LayerStack) {
	t.Helper()
	chain := image.Chain{{Name: "base", Key: slimKey}}
	for i, n := range image.Name(name).Under() {
		chain = append(chain, image.Link{Name: n.String(), Key: st.Layers[i].Key})
	}
	if err := state.WriteImage(l.Dirs, key, state.Image{Name: name, Chain: chain.String(), Layout: state.SlimLayout, Stack: st}); err != nil {
		t.Fatal(err)
	}
}

// A layer's file is its own image when it's on base alone, and on another
// layer, where the file system clones, its parent's file with its own
// image at the next whole MiB: read-only, the parent's bytes as they were,
// and still whole once the parent's file is gone. On a Mac's volume that
// makes no clones it's the same file, copied, and that's said once.
func TestStackRaw(t *testing.T) {
	for _, c := range []struct {
		goos   string
		clones bool
		form   state.StackForm
		warned string
	}{
		{"darwin", true, state.StackClone, ""},
		{"linux", true, state.StackClone, ""},
		{"darwin", false, state.StackCopy, "slim_volume_no_clones volume=/Volumes/data"},
	} {
		l, _, warned, _ := limaOn(t, c.goos)
		forms(l, c.clones)
		bottom, top := layerBytes(layerKey, 5000), layerBytes(topKey, 3<<20)
		one := stackLayer(t, l, "foo", layerKey, slimKey, bottom, 0)
		if one.Form != state.StackImage || one.Parent != "" || len(warned.Names()) != 0 {
			t.Errorf("%s: the bottom layer's %+v, warned %q", c.goos, one, warned.Names())
		}
		two := stackLayer(t, l, "foo+bar", topKey, layerKey, top, 0)
		if two.Form != c.form || two.Parent != "" || two.Own().Offset != 1<<20 || two.Layers[0] != one.Layers[0] {
			t.Errorf("%s: the top layer's %+v", c.goos, two)
		}
		if got := strings.Join(warned.Names(), "\n"); got != c.warned {
			t.Errorf("%s: warned %q, want %q", c.goos, got, c.warned)
		}
		if b, err := os.ReadFile(l.Dirs.SlimLayers(layerKey)); err != nil || !bytes.Equal(b, bottom) {
			t.Errorf("%s: the parent's file changed: %v", c.goos, err)
		}
		if err := os.Remove(l.Dirs.SlimLayers(layerKey)); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(l.Dirs.SlimLayers(topKey))
		want := append(append(slices.Clone(bottom), make([]byte, 1<<20-len(bottom))...), top...)
		if err != nil || !bytes.Equal(b, want) {
			t.Errorf("%s: the file isn't both images: %d bytes, %v", c.goos, len(b), err)
		}
		for _, k := range []string{topKey} {
			if fi, err := os.Stat(l.Dirs.SlimLayers(k)); err != nil || fi.Mode().Perm() != 0o444 {
				t.Errorf("%s: %s's mode %v, %v", c.goos, k, fi.Mode(), err)
			}
		}
		left, _ := filepath.Glob(filepath.Join(l.Dirs.Image(topKey), "*.part"))
		if len(left) != 0 {
			t.Errorf("%s: left %q", c.goos, left)
		}
	}
}

// On Linux where the file system makes no clones, a layer on another is a
// qcow2 overlay of its parent's file, in the format that one has, with the
// layer's image alone written into it at its place, its exact size given:
// so the third layer's is an overlay of an overlay. A failure of either
// command leaves no file.
func TestStackOverlay(t *testing.T) {
	l, stubs := slimStub(t, "linux")
	stackLayer(t, l, "foo", layerKey, slimKey, layerBytes(layerKey, 5000), 0)
	stubs.Reset(t)
	two := stackLayer(t, l, "foo+bar", topKey, layerKey, layerBytes(topKey, 4097), 0)
	three := stackLayer(t, l, "foo+bar+baz", sideKey, topKey, layerBytes(sideKey, 6000), 0)
	if two.Form != state.StackOverlay || two.Parent != layerKey || three.Parent != topKey {
		t.Errorf("stacks %+v, %+v", two, three)
	}
	part := func(key string) string { return filepath.Join(l.Dirs.Image(key), "layers.part") }
	own := func(key string) string { return filepath.Join(l.Dirs.Image(key), "layer.part") }
	opts := " --target-image-opts driver=raw,offset="
	file := ",file.driver=qcow2,file.file.driver=file,file.file.filename="
	want := []string{
		"qemu-img create -q -f qcow2 -b " + l.Dirs.SlimLayers(layerKey) + " -F raw " + part(topKey) + " 1052673",
		"qemu-img convert -n -f raw " + own(topKey) + opts + "1048576,size=4097" + file + part(topKey),
		"qemu-img create -q -f qcow2 -b " + l.Dirs.SlimLayers(topKey) + " -F qcow2 " + part(sideKey) + " 2103152",
		"qemu-img convert -n -f raw " + own(sideKey) + opts + "2097152,size=6000" + file + part(sideKey),
	}
	if got := stubCalls(t, stubs); !slices.Equal(got, want) {
		t.Errorf("ran:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	stubs.Touch(t, "convert-fails")
	const fourth = "eeeeeeeeeeee"
	img, err := takes(t, l, fourth, layerBytes(fourth, 5000), 0).Take(strings.NewReader(""))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := (slimStacks{l}).add(t.Context(), fourth, img, three); msg.IDOf(err) != "stacking_layer_failed" {
		t.Errorf("a convert that fails: %v", err)
	}
	if exists(l.Dirs.SlimLayers(fourth)) || exists(part(fourth)) {
		t.Error("a failed layer left its file")
	}
}

// A layer's file is written beside the image its build gave back, so it
// needs the image's size free again, and a copy its parent's layers' too:
// with less it's refused (disk_low) before anything is written. A clone
// and an overlay need no room for the parent's.
func TestStackRoom(t *testing.T) {
	const gib, size = 1 << 30, 5000
	for _, c := range []struct {
		goos         string
		clones       bool
		parent, free int64
		want         string
	}{
		{"darwin", true, 8 * gib, 0, "disk_low"},
		{"darwin", true, 8 * gib, 2 * gib, ""},
		{"linux", false, 8 * gib, 0, "disk_low"},
		{"linux", false, 8 * gib, 2 * gib, ""},
		{"darwin", false, 8 * gib, 2 * gib, "disk_low"},
		{"darwin", false, size, 2 * gib, ""},
	} {
		l, _ := slimStub(t, c.goos)
		l.Runner = stubtest.ExecRunner{}
		forms(l, c.clones)
		below := stackLayer(t, l, "foo", layerKey, slimKey, layerBytes(layerKey, size), 0)
		below.Layers[0].Size = c.parent
		img, err := takes(t, l, topKey, layerBytes(topKey, size), 0).Take(strings.NewReader(""))
		if err != nil {
			t.Fatal(err)
		}
		l.FreeSpace = func(string) (uint64, error) { return uint64(c.free), nil } //nolint:gosec // never negative
		_, err = slimStacks{l}.add(t.Context(), topKey, img, below)
		if got := msg.IDOf(err); got != c.want || (err == nil) != (c.want == "") {
			t.Errorf("%+v: %v", c, err)
		}
		if c.want != "" && (exists(l.Dirs.SlimLayers(topKey)) || exists(filepath.Join(l.Dirs.Image(topKey), "layers.part"))) {
			t.Errorf("%+v: it left a file", c)
		}
	}
}

// While a layer is put on its parent, no devvm can take the parent's lock,
// as a deletion does, and once the layer's file is there, which keeps the
// parent, any can.
func TestStackHoldsParent(t *testing.T) {
	l, _ := slimStub(t, "linux")
	forms(l, false)
	below := stackLayer(t, l, "foo", layerKey, slimKey, layerBytes(layerKey, 5000), 0)
	lock, err := state.ImageLock(l.Dirs, layerKey)
	if err != nil {
		t.Fatal(err)
	}
	free := func() bool {
		unlock, ok, err := platform.TryLockFile(lock)
		if err != nil {
			t.Fatal(err)
		}
		if ok {
			unlock()
		}
		return ok
	}
	ran := 0
	// Whether the layer's file is there when the lock is first free.
	placed := make(chan bool, 1)
	l.Runner = &stubRecorder{before: func(args []string) {
		ran++
		if free() {
			t.Errorf("a deletion could take the parent's lock before %q", args)
		}
		if args[1] != "convert" {
			return
		}
		go func() {
			for {
				unlock, ok, err := platform.TryLockFile(lock)
				if ok || err != nil {
					placed <- err == nil && exists(l.Dirs.SlimLayers(topKey))
					if ok {
						unlock()
					}
					return
				}
				runtime.Gosched()
			}
		}()
	}}
	img, err := takes(t, l, topKey, layerBytes(topKey, 6000), 0).Take(strings.NewReader(""))
	if err != nil {
		t.Fatal(err)
	}
	if st, err := (slimStacks{l}).add(t.Context(), topKey, img, below); err != nil || st.Form != state.StackOverlay || ran == 0 {
		t.Fatalf("add: %+v, %v, after %d commands", st, err, ran)
	}
	select {
	case there := <-placed:
		if !there {
			t.Error("a deletion could take the parent's lock before the layer's file was there")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the parent's lock is held once the layer is there")
	}
}

// A layer isn't put on a parent that was deleted while it built, its file
// or its record gone, nor on one built again under the same key with other
// bytes, as a devvm with another Lima home can do, not seeing the build VM:
// it's refused, in each form, and leaves no file and no lock held.
func TestStackParentReplaced(t *testing.T) {
	for _, change := range []string{"its file gone", "its record gone", "built again"} {
		for goos, clones := range map[string]bool{"darwin": true, "linux": false} {
			l, _ := slimStub(t, goos)
			l.Runner = stubtest.ExecRunner{}
			forms(l, clones)
			started := stackLayer(t, l, "foo", layerKey, slimKey, layerBytes(layerKey, 5000), 0)
			if err := l.DeleteImage(t.Context(), layerKey); err != nil {
				t.Fatal(err)
			}
			if change != "its file gone" {
				if err := state.RemoveImage(l.Dirs, layerKey); err != nil {
					t.Fatal(err)
				}
			}
			switch change {
			case "its record gone":
				writeTestFile(t, l.Dirs.SlimLayers(layerKey), string(layerBytes(layerKey, 5000)))
			case "built again":
				stackLayer(t, l, "foo", layerKey, slimKey, layerBytes(layerKey, 9000), 0)
			}
			img, err := takes(t, l, topKey, layerBytes(topKey, 6000), 0).Take(strings.NewReader(""))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := (slimStacks{l}).add(t.Context(), topKey, img, started); msg.NamesOf(err) != "image_missing key="+layerKey {
				t.Errorf("%s, %s: %v", goos, change, err)
			}
			if exists(l.Dirs.SlimLayers(topKey)) || exists(filepath.Join(l.Dirs.Image(topKey), "layers.part")) {
				t.Errorf("%s, %s: it left a file", goos, change)
			}
			lock, err := state.ImageLock(l.Dirs, layerKey)
			if err != nil {
				t.Fatal(err)
			}
			// LockHeld would miss a shared one.
			unlock, ok, err := platform.TryLockFile(lock)
			if !ok || err != nil {
				t.Fatalf("%s, %s: the parent's lock free %v, %v", goos, change, ok, err)
			}
			unlock()
		}
	}
}

// A VM on a stack of overlays doesn't start once one in its middle is
// gone, and the refusal names that file.
func TestStackMiddleGone(t *testing.T) {
	l, stubs := slimStub(t, "linux")
	stackLayer(t, l, "foo", layerKey, slimKey, layerBytes(layerKey, 5000), 0)
	stackLayer(t, l, "foo+bar", topKey, layerKey, layerBytes(topKey, 5000), 0)
	stackLayer(t, l, "foo+bar+baz", sideKey, topKey, layerBytes(sideKey, 5000), 0)
	layeredVM(t, l, stubs, slimVMName, sideKey)
	if err := os.Remove(l.Dirs.SlimLayers(topKey)); err != nil {
		t.Fatal(err)
	}
	err := l.Start(t.Context(), slimVMName, backend.Want{}, backend.Confinement{})
	if got, want := msg.NamesOf(err), " why="+l.Dirs.SlimLayers(topKey)+" isn't there"; !strings.HasPrefix(got, "slim_vm_layers_refused ") || !strings.HasSuffix(got, want) {
		t.Errorf("got %q, want its end %q", got, want)
	}
}

// What a layer's deletion is refused with says what frees it: another
// image's unfinished build is deleted by its key, and a damaged record is
// put back or built past, as its VM can't start to be updated.
func TestDeleteLayerSays(t *testing.T) {
	for _, goos := range []string{"darwin", "linux"} {
		l, stubs := slimStub(t, goos)
		stackLayer(t, l, "foo", layerKey, slimKey, layerBytes(layerKey, 5000), 0)
		layeredVM(t, l, stubs, vmname.ImagePrefix+topKey, layerKey)
		refused := func(step, want string) {
			t.Helper()
			if got := msg.NamesOf(l.DeleteImage(t.Context(), layerKey)); got != want {
				t.Errorf("%s: %s: %q, want %q", goos, step, got, want)
			}
		}
		refused("a build on it", "image_in_unfinished builds="+topKey+" image=foo key="+layerKey)
		lock, err := state.ImageLock(l.Dirs, topKey)
		if err != nil {
			t.Fatal(err)
		}
		unlock, ok, err := platform.TryLockFile(lock)
		if err != nil || !ok {
			t.Fatal(ok, err)
		}
		refused("a build on it that runs", "image_in_build build="+topKey+" image=foo key="+layerKey)
		unlock()
		layeredVM(t, l, stubs, slimVMName, layerKey)
		refused("a VM and a build on it", "layer_in_use image=foo key="+layerKey+" vms="+slimVMName.String())
		writeTestFile(t, l.Dirs.ImageRecord(layerKey), "{")
		refused("its record damaged", "layer_record_unread file="+l.Dirs.ImageRecord(layerKey)+" key="+layerKey+" vms="+slimVMName.String())
	}
}

// Base under a machine that's no project VM's says how that one is freed:
// a shared tool's build ends or gc clears it away, and a VM being made
// again, by its name and folder, is finished. An old machine no VM's state
// names, and a machine devvm didn't make, are only named.
func TestDeleteBaseSays(t *testing.T) {
	l, _ := slimStub(t, "darwin")
	old, _ := slimVMName.Aside()
	for _, c := range []struct {
		vm      vmname.VM
		state   bool
		refused string
	}{
		{ToolsVM2, false, "image_in_tools image=base key=" + slimKey + " vms=" + ToolsVM2.String()},
		{old, false, "image_in_use key=" + slimKey + " vms=" + old.String()},
		{"mine", false, "image_in_use key=" + slimKey + " vms=mine"},
		{old, true, "image_in_remake dir=/src/p image=base key=" + slimKey + " vm=" + slimVMName.String()},
	} {
		if err := l.CreateVM(t.Context(), slimKey, slimVMSpec(c.vm)); err != nil {
			t.Fatal(err)
		}
		if c.state {
			st, err := state.New(l.Dirs, slimVMName)
			if err != nil {
				t.Fatal(err)
			}
			st.Image, st.Layout, st.Backend, st.Dir = "base", state.SlimLayout, "lima", "/src/p"
			if err := st.Create(t.Context(), func(*state.VM) error { return nil }); err != nil {
				t.Fatal(err)
			}
		}
		if got := msg.NamesOf(l.DeleteImage(t.Context(), slimKey)); got != c.refused {
			t.Errorf("%s, with state %v: %q, want %q", c.vm, c.state, got, c.refused)
		}
		if err := l.Delete(t.Context(), c.vm); err != nil {
			t.Fatal(err)
		}
	}
}

// A base's instance that a build replaces goes under the VMs and layers on
// base, whose files stay: on Linux, where a VM's disk is an overlay of it,
// only when a build of it was cut short, and no VM on it starts until that
// one's mark goes.
func TestDeleteUnfinished(t *testing.T) {
	for _, goos := range []string{"darwin", "linux"} {
		l, stubs := slimStub(t, goos)
		l.Runner = stubtest.ExecRunner{}
		ctx := t.Context()
		stackLayer(t, l, "foo", layerKey, slimKey, layerBytes(layerKey, 5000), 0)
		layeredVM(t, l, stubs, slimVMName, layerKey)
		inst := vmname.VM(vmname.ImagePrefix + slimKey)
		want := ""
		if goos == "linux" {
			want = "base_in_use key=" + slimKey + " vms=" + slimVMName.String()
			if got := msg.NamesOf(l.DeleteUnfinished(ctx, slimKey, false)); got != want {
				t.Errorf("%s: whole: %q, want %q", goos, got, want)
			}
		}
		// The mark of a build that reached this Lima home through a link.
		link := filepath.Join(t.TempDir(), "lima")
		if err := os.Symlink(l.Dirs.Lima, link); err != nil {
			t.Fatal(err)
		}
		linked := *l
		linked.Dirs.Lima = link
		linked.host = host{&linked}
		mark, err := state.ImageMark(l.Dirs, slimKey, backend.HomeOf(&linked))
		if err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, mark, "")
		err = l.Start(ctx, slimVMName, backend.Want{}, backend.Confinement{})
		if refused := msg.NamesOf(err) == "slim_base_unfinished key="+slimKey+" vm="+slimVMName.String(); refused != (goos == "linux") || !refused && err != nil {
			t.Errorf("%s: a start while base is unfinished: %v", goos, err)
		}
		if err := l.DeleteUnfinished(ctx, slimKey, goos == "linux"); err != nil {
			t.Errorf("%s: %v", goos, msg.NamesOf(err))
		}
		if _, err := l.inspect(ctx, inst); !errors.Is(err, backend.ErrNotFound) {
			t.Errorf("%s: its instance is there: %v", goos, err)
		}
		if !exists(l.Dirs.SlimRoot(slimKey)) || !exists(l.Dirs.SlimLayers(layerKey)) {
			t.Errorf("%s: a file went with it", goos)
		}
		if err := os.Remove(mark); err != nil {
			t.Fatal(err)
		}
		if err := l.Stop(ctx, slimVMName); err != nil {
			t.Fatal(err)
		}
		stubs.Reset(t)
		err = l.Start(ctx, slimVMName, backend.Want{}, backend.Confinement{})
		if refused := msg.IDOf(err) == "slim_base_unfinished"; refused != (goos == "linux") || !refused && err != nil {
			t.Errorf("%s: a start with base's instance gone: %v", goos, err)
		}
		if calls := stubCalls(t, stubs); goos == "linux" && slices.ContainsFunc(calls, func(c string) bool { return strings.HasPrefix(c, "limactl disk") }) {
			t.Errorf("a refused start touched its disks: %q", calls)
		}
	}
}

// Between a layer's file and its record, with its build VM still there, as
// a build that runs or was killed has it, its overlay's parent is under
// that build, named once, and not under a finished image.
func TestDeleteParentOfBuild(t *testing.T) {
	l, stubs := slimStub(t, "linux")
	stackLayer(t, l, "foo", layerKey, slimKey, layerBytes(layerKey, 5000), 0)
	stackLayer(t, l, "foo+bar", topKey, layerKey, layerBytes(topKey, 5000), 0)
	if err := os.Remove(l.Dirs.ImageRecord(topKey)); err != nil {
		t.Fatal(err)
	}
	refused := func(step, want string) {
		t.Helper()
		if got := msg.NamesOf(l.DeleteImage(t.Context(), layerKey)); got != want {
			t.Errorf("%s: %q, want %q", step, got, want)
		}
	}
	refused("its file alone", "image_in_unfinished builds="+topKey+" image=foo key="+layerKey)
	layeredVM(t, l, stubs, vmname.ImagePrefix+topKey, layerKey)
	refused("its file and its VM", "image_in_unfinished builds="+topKey+" image=foo key="+layerKey)
	lock, err := state.ImageLock(l.Dirs, topKey)
	if err != nil {
		t.Fatal(err)
	}
	unlock, ok, err := platform.TryLockFile(lock)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	defer unlock()
	refused("its build running", "image_in_build build="+topKey+" image=foo key="+layerKey)
}

// A parent that a layer's file is an overlay of isn't deleted when this
// run reaches devvm's folders by another path than the file names.
func TestDeleteParentOtherPath(t *testing.T) {
	l, _ := slimStub(t, "linux")
	stackLayer(t, l, "foo", layerKey, slimKey, layerBytes(layerKey, 5000), 0)
	stackLayer(t, l, "foo+bar", topKey, layerKey, layerBytes(topKey, 5000), 0)
	link := filepath.Join(t.TempDir(), "data")
	if err := os.Symlink(l.Dirs.Data, link); err != nil {
		t.Fatal(err)
	}
	l.Dirs.Data = link
	if err := l.DeleteImage(t.Context(), layerKey); msg.IDOf(err) != "image_under_others" || !exists(l.Dirs.SlimLayers(layerKey)) {
		t.Errorf("got %v", msg.NamesOf(err))
	}
}

// An option's value has its commas doubled, as QEMU reads them.
func TestOptValue(t *testing.T) {
	if got := optValue("/a,b/c"); got != "/a,,b/c" {
		t.Errorf("got %q", got)
	}
}

// layeredVM makes a VM on foo, bar's parent, or on both, and returns its
// stack and its disks' names.
func layeredVM(t *testing.T, l *Lima, stubs *stubtest.Stubs, vm vmname.VM, key string) (string, []string) {
	t.Helper()
	if err := l.CreateVM(t.Context(), key, slimVMSpec(vm)); err != nil {
		t.Fatal(err)
	}
	in, err := l.inspect(t.Context(), vm)
	if err != nil {
		t.Fatal(err)
	}
	if names := slimNamed(in); len(names) == 3 && strings.HasSuffix(names[2], "-layers") {
		return layersOf(in), names
	}
	t.Fatalf("%s's disks %v; %q", vm, slimNamed(in), stubCalls(t, stubs))
	return "", nil
}

// A VM on layers is a clone of base's image with the stack on its kernel's
// command line and a third disk, which each start makes again from the
// stack's one file, in its own format, after putting the command line
// where Lima boots it. A VM made on base alone has neither.
func TestLayeredVM(t *testing.T) {
	for _, c := range []struct {
		goos, format string
	}{{"darwin", ""}, {"linux", "qcow2"}} {
		l, stubs := slimStub(t, c.goos)
		stackLayer(t, l, "foo", layerKey, slimKey, layerBytes(layerKey, 5000), 0)
		two := stackLayer(t, l, "foo+bar", topKey, layerKey, layerBytes(topKey, 5000), 0)
		layers, names := layeredVM(t, l, stubs, slimVMName, topKey)
		if layers != two.Cmdline() || !strings.HasPrefix(layers, topKey+"@1+1,"+layerKey+"@0+1") {
			t.Errorf("%s: the VM's stack %q, want %q", c.goos, layers, two.Cmdline())
		}
		base := vmname.ImagePrefix + slimKey
		if clone := cloneOf(t, stubCalls(t, stubs), slimVMName); !strings.HasPrefix(clone, "limactl clone --tty=false "+base+" ") {
			t.Errorf("%s: not a clone of base: %s", c.goos, clone)
		}
		// Lima's own file, as a clone keeps its source's.
		cmdline := filepath.Join(l.Dirs.LimaVM(slimVMName), "kernel.cmdline")
		for _, was := range []string{"quiet devvm.base=x", ""} {
			writeTestFile(t, cmdline, was)
			stubs.Reset(t)
			if err := l.Start(t.Context(), slimVMName, backend.Want{}, backend.Confinement{}); err != nil {
				t.Fatal(err)
			}
			b, err := os.ReadFile(cmdline) //nolint:gosec // the test's own file
			if err != nil || !strings.HasSuffix(string(b), " devvm.layers="+layers) || !strings.Contains(string(b), "devvm.image="+slimKey) ||
				strings.Count(string(b), "systemd.ssh_auto=no ") != 1 {
				t.Errorf("%s: Lima boots %q, %v", c.goos, b, err)
			}
			calls := stubCalls(t, stubs)
			file := l.Dirs.SlimLayers(topKey)
			if c.goos == "darwin" && !slices.Contains(calls, "limactl disk import --tty=false "+names[2]+" "+file) {
				t.Errorf("its layers' disk isn't the stack's file: %q", calls)
			}
			if c.goos == "linux" && !slices.ContainsFunc(calls, func(s string) bool {
				return strings.HasPrefix(s, "qemu-img create -q -f qcow2 -b "+file+" -F "+c.format+" ")
			}) {
				t.Errorf("its layers' disk isn't an overlay of the stack's file: %q", calls)
			}
			if !slices.Contains(calls, "limactl disk delete --tty=false --force "+strings.Join(names, " ")) {
				t.Errorf("%s: its old disks aren't deleted in one call: %q", c.goos, calls)
			}
			if err := l.Stop(t.Context(), slimVMName); err != nil {
				t.Fatal(err)
			}
		}
		if err := l.Delete(t.Context(), slimVMName); err != nil {
			t.Fatal(err)
		}
		for _, n := range names {
			if exists(slimDisks{l}.dir(n)) {
				t.Errorf("%s: %s is still there", c.goos, n)
			}
		}
	}
}

// A VM whose image devvm 0.2.1 made has a config that leaves systemd's ssh
// sockets on, and so has a build VM cloned from that image, on layers or
// not: each start turns them off in the file Lima boots from, once, with
// no edit, which would give the VM new ssh host keys. What the user set by
// hand stays: the setting in the file isn't undone or repeated, nor is
// either value in the config.
func TestStartTurnsSSHSocketsOff(t *testing.T) {
	const off = " systemd.ssh_auto=no"
	for name, c := range map[string]struct {
		key, config, file, added string // the VM's image; more of its config's line; its file's end; what the start adds
	}{
		"on base":                    {slimKey, "", "", off},
		"on layers":                  {topKey, "", "", off},
		"on base, off in its file":   {slimKey, "", off, off},
		"on layers, off in its file": {topKey, "", off, off},
		"on base, off in its config": {slimKey, off, off, ""},
		"on layers, off by config":   {topKey, off, "", ""},
		"on base, on by config":      {slimKey, " systemd.ssh_auto=yes", "", ""},
	} {
		for _, goos := range []string{"darwin", "linux"} {
			l, stubs := slimStub(t, goos)
			stackLayer(t, l, "foo", layerKey, slimKey, layerBytes(layerKey, 5000), 0)
			stackLayer(t, l, "foo+bar", topKey, layerKey, layerBytes(topKey, 5000), 0)
			if err := l.CreateVM(t.Context(), c.key, slimVMSpec(slimVMName)); err != nil {
				t.Fatal(err)
			}
			in, err := l.inspect(t.Context(), slimVMName)
			if err != nil {
				t.Fatal(err)
			}
			line := strings.Replace(in.Config.Images[0].Kernel.Cmdline, off, "", 1) + c.config
			if err := l.edit(t.Context(), slimVMName, "--set", ".images[0].kernel.cmdline = "+yqJSON(line)); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(l.Dirs.LimaVM(slimVMName), "kernel.cmdline")
			writeTestFile(t, path, line+c.file)
			for range 2 {
				stubs.Reset(t)
				if err := l.Start(t.Context(), slimVMName, backend.Want{}, backend.Confinement{}); err != nil {
					t.Fatal(err)
				}
				if b, err := os.ReadFile(path); err != nil || string(b) != line+c.added { //nolint:gosec // the test's own file
					t.Errorf("%s, %s: Lima boots %q, %v; want %q", goos, name, b, err, line+c.added)
				}
				if calls := stubCalls(t, stubs); slices.ContainsFunc(calls, func(s string) bool { return strings.HasPrefix(s, "limactl edit") }) {
					t.Errorf("%s, %s: edited: %q", goos, name, calls)
				}
				if err := l.Stop(t.Context(), slimVMName); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
}

// A VM whose layers' file is gone, or isn't the one its record and its
// command line say, doesn't start, naming the file, the image and why, and
// nothing of its disks is touched.
func TestLayersRefused(t *testing.T) {
	remove := func(t *testing.T, l *Lima, key string) {
		t.Helper()
		if err := os.Remove(l.Dirs.SlimLayers(key)); err != nil {
			t.Fatal(err)
		}
	}
	for name, c := range map[string]struct {
		goos, why string
		spoil     func(t *testing.T, l *Lima, one, two *state.LayerStack)
	}{
		"the file is gone": {"darwin", "it isn't there", func(t *testing.T, l *Lima, _, _ *state.LayerStack) { remove(t, l, topKey) }},
		"its record is gone": {"darwin", "record.json", func(t *testing.T, l *Lima, _, _ *state.LayerStack) {
			if err := os.Remove(l.Dirs.ImageRecord(topKey)); err != nil {
				t.Fatal(err)
			}
		}},
		"other layers": {"darwin", "it holds other layers", func(t *testing.T, l *Lima, _, two *state.LayerStack) {
			st := *two
			st.Layers = slices.Clone(two.Layers)
			st.Layers[1].Size += 2 << 20
			recordLayer(t, l, "foo+bar", topKey, &st)
		}},
		"a header": {"darwin", "a disk image's header", func(t *testing.T, l *Lima, _, two *state.LayerStack) {
			remove(t, l, topKey)
			writeReadOnly(t, l.Dirs.SlimLayers(topKey), append(qcow2Head(), make([]byte, int(two.End())-len(qcow2Head()))...))
		}},
		"cut short": {"darwin", "isn't as long as its layers", func(t *testing.T, l *Lima, _, two *state.LayerStack) {
			remove(t, l, topKey)
			writeReadOnly(t, l.Dirs.SlimLayers(topKey), make([]byte, two.End()-1))
		}},
		"an overlay of another file": {"linux", "not an overlay of", func(t *testing.T, l *Lima, _, _ *state.LayerStack) {
			remove(t, l, topKey)
			writeReadOnly(t, l.Dirs.SlimLayers(topKey), []byte("QFI\xfb/etc/shadow\nraw"))
		}},
		"an overlay in another format": {"linux", "not an overlay of", func(t *testing.T, l *Lima, _, _ *state.LayerStack) {
			remove(t, l, topKey)
			writeReadOnly(t, l.Dirs.SlimLayers(topKey), []byte("QFI\xfb"+l.Dirs.SlimLayers(layerKey)+"\nqcow2"))
		}},
		"a raw file where an overlay was": {"linux", "not an overlay of", func(t *testing.T, l *Lima, _, two *state.LayerStack) {
			remove(t, l, topKey)
			writeReadOnly(t, l.Dirs.SlimLayers(topKey), make([]byte, two.End()))
		}},
		"the file below is gone": {"linux", "isn't there", func(t *testing.T, l *Lima, _, _ *state.LayerStack) { remove(t, l, layerKey) }},
		"the file below was built again": {"linux", "holds other layers than the ones it was built on", func(t *testing.T, l *Lima, one, _ *state.LayerStack) {
			st := *one
			st.Layers = slices.Clone(one.Layers)
			st.Layers[0].SHA256 = strings.Repeat("0", 64)
			recordLayer(t, l, "foo", layerKey, &st)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			l, stubs := slimStub(t, c.goos)
			one := stackLayer(t, l, "foo", layerKey, slimKey, layerBytes(layerKey, 5000), 0)
			two := stackLayer(t, l, "foo+bar", topKey, layerKey, layerBytes(topKey, 5000), 0)
			layeredVM(t, l, stubs, slimVMName, topKey)
			c.spoil(t, l, one, two)
			stubs.Reset(t)
			err := l.Start(t.Context(), slimVMName, backend.Want{}, backend.Confinement{})
			m, ok := errors.AsType[msg.M](err)
			if !ok || m.ID() != "slim_vm_layers_refused" || !strings.Contains(m.Names(), c.why) ||
				!strings.Contains(m.Names(), "file="+l.Dirs.SlimLayers(topKey)) || !strings.Contains(m.Names(), "vm="+slimVMName.String()) {
				t.Errorf("got %v", err)
			}
			if got := stubCalls(t, stubs); slices.ContainsFunc(got, func(c string) bool { return strings.HasPrefix(c, "limactl") && !strings.HasPrefix(c, "limactl list") }) {
				t.Errorf("ran %q", got)
			}
		})
	}
}

// A slim VM's config must name its own layers' disk exactly when its
// kernel's command line names layers.
func TestSlimOfLayers(t *testing.T) {
	l, _, _ := testLima(t, "darwin")
	disk := func(role string) limaDisk {
		return limaDisk{Name: "devvm-0123456789abcd-01234567-" + role, Format: ptr(false), Mount: ptr(false)}
	}
	in := func(cmdline string, roles ...string) instance {
		var ds []limaDisk
		for _, r := range roles {
			ds = append(ds, disk(r))
		}
		return instance{Name: slimVMName, Config: &config{
			AdditionalDisks: ds,
			Images: []limaImage{{Location: "/t", Kernel: &limaKernel{
				Location: filepath.Join(l.Dirs.Kernel(bundleKey), "kernel"), Cmdline: "quiet devvm.base=fedcba987654 devvm.image=" + slimKey + cmdline,
			}}},
		}}
	}
	stack := " devvm.layers=" + topKey + "@1+1," + layerKey + "@0+1"
	s, ok, err := slimDisks{l}.of(in(stack, "root", "mods", "layers"), backend.Kernel{})
	if err != nil || !ok || s.layers != strings.TrimPrefix(stack, " devvm.layers=") || s.sources[2] != l.Dirs.SlimLayers(topKey) {
		t.Errorf("of = %+v, %v, %v", s, ok, err)
	}
	for name, bad := range map[string]instance{
		"layers with no disk":     in(stack, "root", "mods"),
		"a disk with no layers":   in("", "root", "mods", "layers"),
		"the disks out of order":  in(stack, "root", "layers", "mods"),
		"two layers disks":        in(stack, "root", "mods", "layers", "layers"),
		"a list that isn't one":   in(" devvm.layers=../../etc@0+1", "root", "mods", "layers"),
		"an unknown role's disk":  in(stack, "root", "mods", "carry"),
		"the layers disk for two": in(stack, "root", "layers", "layers"),
	} {
		if _, ok, err := (slimDisks{l}).of(bad, backend.Kernel{}); !ok || msg.IDOf(err) != "slim_vm_config_refused" {
			t.Errorf("%s: %v, %v", name, ok, err)
		}
	}
}

// A VM's smallest disk on layers is base's template, with its topmost
// Docker data in whole GiB: a VM asked to be smaller is refused, and one
// that asks for nothing gets the default, or more when the data needs it.
func TestLayersDisk(t *testing.T) {
	l, stubs := slimStub(t, "darwin")
	ctx := t.Context()
	stackLayer(t, l, "foo", layerKey, slimKey, layerBytes(layerKey, 5000), 0)
	stackLayer(t, l, "foo+bar", topKey, layerKey, layerBytes(topKey, 5000), 1<<30+1)
	stackLayer(t, l, "foo+baz", sideKey, layerKey, layerBytes(sideKey, 5000), 30<<30)
	for key, want := range map[string]float64{layerKey: 4, topKey: 6, sideKey: 34} {
		if got, err := l.ImageDisk(ctx, key); err != nil || got != want {
			t.Errorf("ImageDisk(%s) = %g, %v, want %g", key, got, err, want)
		}
	}
	spec := slimVMSpec(slimVMName)
	spec.Size.DiskGiB = 5
	if err := l.CreateVM(ctx, topKey, spec); msg.NamesOf(err) != "disk_below_image min=6 want=5" {
		t.Errorf("too small a disk: %v", msg.NamesOf(err))
	}
	spec.Size.DiskGiB = 4
	if err := l.CreateVM(ctx, layerKey, spec); err != nil {
		t.Errorf("4 GiB on a layer with no Docker data: %v", msg.NamesOf(err))
	}
	for key, want := range map[string]string{topKey: "--disk 20", sideKey: "--disk 34"} {
		vm := vmname.VM("devvm-" + key[:1] + "-0123456789abce")
		spec := slimVMSpec(vm)
		spec.Size.DiskGiB = 0
		stubs.Reset(t)
		if err := l.CreateVM(ctx, key, spec); err != nil {
			t.Fatal(err)
		}
		if got := stubCalls(t, stubs); !strings.Contains(strings.Join(got, "\n"), want) {
			t.Errorf("%s: %q, want %s", key, got, want)
		}
	}
}

// A layer's image stays while a VM boots it, running or not, on either
// host, with what to do about the VM; on Linux the file below an overlay
// stays for the images and VMs that read through it, where a clone needs
// nothing of its parent's. Base's stays while any layer's image is there.
// A layer nothing needs goes, with its file and what a build left of it.
func TestDeleteLayer(t *testing.T) {
	for _, goos := range []string{"darwin", "linux"} {
		l, stubs := slimStub(t, goos)
		ctx := t.Context()
		stackLayer(t, l, "foo", layerKey, slimKey, layerBytes(layerKey, 5000), 0)
		stackLayer(t, l, "foo+bar", topKey, layerKey, layerBytes(topKey, 5000), 0)
		layeredVM(t, l, stubs, slimVMName, topKey)
		other := vmname.VM("devvm-q-0123456789abce")
		layeredVM(t, l, stubs, other, layerKey)
		inUse := func(step, key, want string) {
			t.Helper()
			if got := msg.NamesOf(l.DeleteImage(ctx, key)); got != want {
				t.Errorf("%s: %s: %q, want %q", goos, step, got, want)
			}
		}
		both := slimVMName.String() + " " + other.String()
		users := other.String()
		if goos == "linux" {
			users = both
		}
		inUse("a VM on it", topKey, "layer_in_use image=foo+bar key="+topKey+" vms="+slimVMName.String())
		inUse("a VM on it, or on one over it", layerKey, "layer_in_use image=foo key="+layerKey+" vms="+users)
		if err := l.Delete(ctx, slimVMName); err != nil {
			t.Fatal(err)
		}
		if err := l.Delete(ctx, other); err != nil {
			t.Fatal(err)
		}
		inUse("layers on base", slimKey, "image_under_others above=foo ("+layerKey+"), foo+bar ("+topKey+") image=base key="+slimKey+" keys="+layerKey+" "+topKey)
		if goos == "linux" {
			inUse("an overlay of it", layerKey, "image_under_others above=foo+bar ("+topKey+") image=foo key="+layerKey+" keys="+topKey)
		}
		writeTestFile(t, filepath.Join(l.Dirs.Image(topKey), "layers.part"), "a killed build's")
		for _, k := range []string{topKey, layerKey} {
			if err := l.DeleteImage(ctx, k); err != nil {
				t.Errorf("%s: %s with no user: %v", goos, k, msg.NamesOf(err))
			}
			if left, _ := filepath.Glob(filepath.Join(l.Dirs.Image(k), "*")); !slices.Equal(left, []string{l.Dirs.ImageRecord(k)}) {
				t.Errorf("%s: %s left %q", goos, k, left)
			}
		}
		if err := l.DeleteImage(ctx, slimKey); err != nil {
			t.Errorf("%s: base with no user: %v", goos, msg.NamesOf(err))
		}
	}
}

// Where clones share blocks, a layer whose parent's image is deleted while
// another is on it keeps its VMs starting, as its file holds both.
func TestParentDeletedUnderClone(t *testing.T) {
	l, stubs := slimStub(t, "darwin")
	stackLayer(t, l, "foo", layerKey, slimKey, layerBytes(layerKey, 5000), 0)
	stackLayer(t, l, "foo+bar", topKey, layerKey, layerBytes(topKey, 5000), 0)
	layeredVM(t, l, stubs, slimVMName, topKey)
	if err := l.DeleteImage(t.Context(), layerKey); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if err := l.Start(t.Context(), slimVMName, backend.Want{}, backend.Confinement{}); err != nil {
		t.Errorf("the VM on the layer above: %v", msg.NamesOf(err))
	}
}

// What a layer takes is its own image, whatever its file's length, and the
// images below it that no file left counts: the lowest one's, and of two
// as low the first by key's, so they add up to what's on the disk. A copy
// and an overlay count their whole file.
func TestLayerSize(t *testing.T) {
	l, _ := slimStub(t, "darwin")
	one := stackLayer(t, l, "foo", layerKey, slimKey, layerBytes(layerKey, 1<<20), 0).Own().Size
	two := stackLayer(t, l, "foo+bar", topKey, layerKey, layerBytes(topKey, 8192), 0).Own().Size
	side := stackLayer(t, l, "foo+baz", sideKey, layerKey, layerBytes(sideKey, 12288), 0).Own().Size
	sizes := func(step string, want map[string]int64) {
		t.Helper()
		for k, n := range want {
			if got, err := l.ImageSize(t.Context(), k); err != nil || got != n {
				t.Errorf("%s: %s takes %d, %v, want %d", step, k, got, err, n)
			}
		}
	}
	sizes("all three", map[string]int64{layerKey: one, topKey: two, sideKey: side})
	if err := l.DeleteImage(t.Context(), layerKey); err != nil {
		t.Fatal(err)
	}
	if err := state.RemoveImage(l.Dirs, layerKey); err != nil {
		t.Fatal(err)
	}
	sizes("their parent gone", map[string]int64{topKey: two + one, sideKey: side})
	forms(l, false)
	copied := "eeeeeeeeeeee"
	stackLayer(t, l, "foo+bar+qux", copied, topKey, layerBytes(copied, 8192), 0)
	got, err := l.ImageSize(t.Context(), copied)
	if err != nil || got < one+two {
		t.Errorf("a copy takes %d, %v, and holds %d of its parents'", got, err, one+two)
	}
	sizes("beside a copy", map[string]int64{topKey: two + one})
}

// Images lists a slim layer by its file, one without a record too, as a
// build cut short before it left it, and a build VM by its instance, each
// key once.
func TestImagesListsLayers(t *testing.T) {
	l, stubs := slimStub(t, "darwin")
	stackLayer(t, l, "foo", layerKey, slimKey, layerBytes(layerKey, 5000), 0)
	writeReadOnly(t, l.Dirs.SlimLayers(topKey), make([]byte, 8192))
	stubs.VM(t, vmname.ImagePrefix+topKey, "Stopped")
	if err := os.MkdirAll(l.Dirs.Image(sideKey), 0o700); err != nil {
		t.Fatal(err)
	}
	got, err := l.Images(t.Context())
	slices.Sort(got)
	if want := []string{slimKey, layerKey, topKey}; err != nil || !slices.Equal(got, slices.Sorted(slices.Values(want))) {
		t.Errorf("Images = %v, %v, want %v", got, err, want)
	}
}

// Backing lists each file a VM on layers reads, through every overlay on
// Linux, so gc keeps them all.
func TestLayersBacking(t *testing.T) {
	for goos, want := range map[string][]string{"darwin": {topKey}, "linux": {topKey, layerKey}} {
		l, stubs := slimStub(t, goos)
		stackLayer(t, l, "foo", layerKey, slimKey, layerBytes(layerKey, 5000), 0)
		stackLayer(t, l, "foo+bar", topKey, layerKey, layerBytes(topKey, 5000), 0)
		layeredVM(t, l, stubs, slimVMName, topKey)
		bs, err := (&housekeeping{l}).Backing(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{layerKey, topKey} {
			has := slices.Contains(bs, backend.Backing{VM: slimVMName, File: l.Dirs.SlimLayers(key)})
			if has != slices.Contains(want, key) {
				t.Errorf("%s: %s's file listed %v: %v", goos, key, has, bs)
			}
		}
	}
}

// A volume on a Mac that makes no clones is said at each start, in place
// of the warning for a Lima home on another volume, and neither on one
// that does, nor on Linux, where an overlay needs none.
func TestVolumeNoClones(t *testing.T) {
	for _, c := range []struct {
		goos         string
		clones, same bool
		want         string
	}{
		{"darwin", false, true, "slim_volume_no_clones volume=/Volumes/data"},
		{"darwin", false, false, "slim_volume_no_clones volume=/Volumes/data"},
		{"darwin", true, true, ""},
		{"linux", false, true, ""},
	} {
		l, _, warned, _ := limaOn(t, c.goos)
		l.Runner = stubtest.ExecRunner{}
		slimImage(t, l)
		forms(l, c.clones)
		l.SameVolume = func(string, string) bool { return c.same }
		if err := l.CreateVM(t.Context(), slimKey, slimVMSpec(slimVMName)); err != nil {
			t.Fatal(err)
		}
		if err := l.Start(t.Context(), slimVMName, backend.Want{}, backend.Confinement{}); err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(warned.Names(), "\n"); got != c.want {
			t.Errorf("%s, clones %v, one volume %v: warned %q, want %q", c.goos, c.clones, c.same, got, c.want)
		}
	}
}

// Each place a layer's build can be killed leaves something that Images
// lists and no record, so the next build finds it left over, and one over
// it, once that's deleted, is whole. Killed as it's interrupted, nothing
// is left.
func TestLayerBuildCutShort(t *testing.T) {
	sandboxed(t, "darwin")
	for _, at := range []string{"start", "shell", "stop", "delete"} {
		l, _ := slimStub(t, "darwin")
		ctx, kill := context.WithCancel(t.Context())
		defer kill()
		killed := false
		l.Runner = &stubRecorder{before: func(args []string) {
			// A start runs in sandbox-exec, after its arguments.
			i := slices.IndexFunc(args, func(a string) bool { return filepath.Base(a) == "limactl" })
			if i >= 0 && i+1 < len(args) && args[i+1] == at {
				killed = true
				kill()
			}
		}}
		if _, err := l.BuildImage(ctx, layerOn(t, l, "foo", layerKey, slimKey, layerBytes(layerKey, 5000), 0)); err == nil || !killed {
			t.Errorf("killed at its %s (%v), and it gave %v", at, killed, err)
		}
		l.Runner = stubtest.ExecRunner{}
		keys, err := l.Images(t.Context())
		if err != nil || !slices.Contains(keys, layerKey) {
			t.Errorf("killed at its %s: Images %v, %v", at, keys, err)
		}
		if err := l.DeleteImage(t.Context(), layerKey); err != nil {
			t.Fatalf("killed at its %s: deleting what it left: %v", at, msg.NamesOf(err))
		}
		built, err := l.BuildImage(t.Context(), layerOn(t, l, "foo", layerKey, slimKey, layerBytes(layerKey, 6000), 0))
		if err != nil || built.Stack == nil || built.Stack.Own().Size != 6000 {
			t.Errorf("killed at its %s, then built: %+v, %v", at, built.Stack, err)
		}
	}
}
