package build

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/backend/backendtest"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/platform"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/vmname"
)

const takenKey = "0123456789ab"

// newTake is a layer's take into a folder of its own.
func newTake(t *testing.T) *layerTake {
	t.Helper()
	return &layerTake{
		dirs: paths.Dirs{Data: t.TempDir()}, image: "docker", key: takenKey,
		space: func(string, int64) error { return nil },
	}
}

// A layer's image is kept whole, with its SHA-256 and the size of its
// Docker data, however the stream is cut into reads, over what a killed
// build left there, and goes, its empty folder with it, when nothing took
// it.
func TestLayerTake(t *testing.T) {
	out := backendtest.LayerOut(takenKey, 1, 12345)
	img := out[bytes.IndexByte(out, '\n')+1:]
	for name, r := range map[string]io.Reader{"whole": bytes.NewReader(out), "a byte at a time": iotest.OneByteReader(bytes.NewReader(out))} {
		tk := newTake(t)
		write(t, filepath.Join(tk.dirs.Image(takenKey), "layer.part"), "a killed build's")
		got, err := tk.take(r)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		sum := sha256.Sum256(img)
		if got.Size != int64(len(img)) || got.Seed != 12345 || got.SHA256 != hex.EncodeToString(sum[:]) {
			t.Errorf("%s: %+v", name, got)
		}
		if kept, err := os.ReadFile(got.File); err != nil || !bytes.Equal(kept, img) {
			t.Errorf("%s: kept %d bytes, %v", name, len(kept), err)
		}
		tk.discard()
		if _, err := os.Lstat(tk.dirs.Image(takenKey)); err == nil {
			t.Errorf("%s: its folder is still there", name)
		}
	}
}

// A layer's script ran as root in the VM that gives back its image, so it
// can send anything: each of these is refused, and nothing of it kept.
func TestLayerTakeHostile(t *testing.T) {
	good := backendtest.LayerOut(takenKey, 1, 0)
	img := good[bytes.IndexByte(good, '\n')+1:]
	line := func(key, size, seed string) string { return "devvm-layer " + key + " " + size + " " + seed + "\n" }
	with := func(change func(img []byte)) []byte {
		b := slices.Clone(img)
		change(b)
		return append([]byte(line(takenKey, "8192", "0")), b...)
	}
	huge := fmt.Sprint(layerMax + 1)
	for name, out := range map[string][]byte{
		"nothing":                       nil,
		"no line":                       img,
		"a line that never ends":        bytes.Repeat([]byte("devvm-layer "), 1<<16),
		"text before the line":          append([]byte("Welcome!\n"), good...),
		"a forged line before the real": append([]byte(line(takenKey, "4096", "0")), good...),
		"a forged line of no bytes":     append([]byte(line(takenKey, "0", "0")), good...),
		"another layer's line":          append([]byte(line("bbbbbbbbbbbb", "8192", "0")), img...),
		"another layer's image":         append([]byte(line(takenKey, "8192", "0")), backendtest.LayerOut("bbbbbbbbbbbb", 1, 0)[len(good)-len(img):]...),
		"a size below none":             append([]byte(line(takenKey, "-8192", "0")), img...),
		"a size in hex":                 append([]byte(line(takenKey, "0x2000", "0")), img...),
		"a size with a sign":            append([]byte(line(takenKey, "+8192", "0")), img...),
		"a size no number holds":        append([]byte(line(takenKey, strings.Repeat("9", 40), "0")), img...),
		"a size over the VM's disk":     append([]byte(line(takenKey, huge, "0")), img...),
		"a seed over the VM's disk":     append([]byte(line(takenKey, "8192", huge)), img...),
		"a seed below none":             append([]byte(line(takenKey, "8192", "-1")), img...),
		"no seed":                       append([]byte("devvm-layer "+takenKey+" 8192\n"), img...),
		"spaces":                        append([]byte(line(takenKey, " 8192", "0")), img...),
		"a return":                      append([]byte("devvm-layer "+takenKey+" 8192 0\r\n"), img...),
		"cut short":                     good[:len(good)-1],
		"a byte after it":               append(slices.Clone(good), 'x'),
		"a qcow2 header":                with(func(b []byte) { copy(b, "QFI\xfb\x00\x00\x00\x03") }),
		"no EROFS":                      with(func(b []byte) { b[1024] = 0 }),
		"another label":                 with(func(b []byte) { copy(b[1024+64:], "devvm-root\x00") }),
		"more blocks than the file":     with(func(b []byte) { b[1024+36] = 3 }),
	} {
		tk := newTake(t)
		got, err := tk.take(bytes.NewReader(out))
		if msg.IDOf(err) != "slim_layer_refused" || got != (backend.LayerImage{}) {
			t.Errorf("%s: %+v, %v", name, got, msg.NamesOf(err))
		}
		tk.discard()
		if _, err := os.Lstat(tk.dirs.Image(takenKey)); err == nil {
			t.Errorf("%s: something of it is kept", name)
		}
	}
	// The line alone is read before anything is written, and the space it
	// asks for checked first.
	tk := newTake(t)
	full := errors.New("no room")
	tk.space = func(_ string, size int64) error {
		if size != 8192 {
			t.Errorf("asked for %d bytes", size)
		}
		return full
	}
	if _, err := tk.take(bytes.NewReader(good)); !errors.Is(err, full) {
		t.Errorf("no room: %v", err)
	}
	// A read that fails says so, as the layer's and not base's.
	tk = newTake(t)
	_, err := tk.take(io.MultiReader(bytes.NewReader(good[:len(good)-100]), iotest.ErrReader(errors.New("the VM went away"))))
	if got := msg.NamesOf(err); !strings.HasPrefix(got, "slim_layer_refused image=docker key="+takenKey+" ") || !strings.Contains(got, "the VM went away") {
		t.Errorf("a read that fails: %q", got)
	}
}

// builtLayers builds the images names on st's slim base, and returns each
// one's key.
func builtLayers(t *testing.T, st *slimTest, names ...image.Name) []string {
	t.Helper()
	st.f.SlimOut = st.s.Out(st.out)
	var keys []string
	for _, n := range names {
		if err := (Builds{st.b}).Build(t.Context(), n); err != nil {
			t.Fatal(err)
		}
		k, err := st.b.Key(n)
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, k)
	}
	return keys
}

// A slim layer's record keeps its stack, as its backend made it, and its
// key is none that devvm 0.2.1 gave one, whose layout it hashed as slim. A
// layer rebuilt gets a new key, and the one before it keeps its record.
func TestBuildSlimLayerStack(t *testing.T) {
	st := newSlimTest(t)
	st.b.Force = true
	for _, n := range []string{"wg", "top"} {
		write(t, filepath.Join(st.b.Dirs.Layers(), n+".sh"), "#!/bin/bash\necho "+n+"\n")
	}
	st.f.LayerOut = func(key string) []byte { return backendtest.LayerOut(key, 1, 7) }
	keys := builtLayers(t, st, "wg", "wg+top")
	wg, top := record(t, st.b, keys[0]), record(t, st.b, keys[1])
	if wg.Stack == nil || wg.Stack.Form != state.StackImage || wg.Stack.Own().Key != keys[0] || wg.Stack.Seed() != 7 || wg.Layout != state.SlimLayout {
		t.Errorf("the bottom layer's record: %+v", wg)
	}
	if top.Stack == nil || len(top.Stack.Layers) != 2 || top.Stack.Layers[0] != wg.Stack.Layers[0] || top.Stack.Own().Offset != state.WholeMiB(8192) {
		t.Errorf("the top layer's: %+v", top.Stack)
	}
	in, err := st.b.inputs()
	if err != nil {
		t.Fatal(err)
	}
	plans, err := st.b.plan(in, "wg")
	if err != nil {
		t.Fatal(err)
	}
	old := plans[1].Input
	if old.Layout = string(state.SlimLayout); old.Key() == keys[0] {
		t.Error("a layer has the key one of devvm 0.2.1's could have")
	}
	if spec := lastSpec(t, st.f); spec.Layout != state.SlimLayout {
		t.Errorf("built in the layout %q", spec.Layout)
	}
	// Rebuilt, while the backend keeps the old one, as it does under a VM.
	st.f.Errs = map[string]error{"DeleteImage": msg.LayerInUse("wg", keys[0], "devvm-a-0123456789abcd")}
	if err := (Builds{st.b}).Rebuild(t.Context(), "wg"); err != nil {
		t.Fatal(err)
	}
	now, err := st.b.Key("wg")
	if err != nil || now == keys[0] {
		t.Fatalf("rebuilt with the key %s, %v", now, err)
	}
	if kept := record(t, st.b, keys[0]); kept.Stack == nil || !slices.Equal(kept.Stack.Sums(), wg.Stack.Sums()) {
		t.Errorf("the old layer's record: %+v", kept.Stack)
	}
	if !slices.ContainsFunc(st.said.Names(), func(s string) bool { return strings.HasPrefix(s, "layer_in_use image=wg key="+keys[0]) }) {
		t.Errorf("said %q", st.said.Names())
	}
}

// A slim layer whose pack gives back something else fails its build,
// leaving no record and nothing in its folder.
func TestBuildSlimLayerRefused(t *testing.T) {
	st := newSlimTest(t)
	write(t, filepath.Join(st.b.Dirs.Layers(), "wg.sh"), "#!/bin/bash\necho wg\n")
	st.f.SlimOut = st.s.Out(st.out)
	st.f.LayerOut = func(string) []byte { return []byte("hello\n") }
	if err := (Builds{st.b}).Build(t.Context(), "wg"); msg.IDOf(err) != "slim_layer_refused" {
		t.Fatalf("got %v", msg.NamesOf(err))
	}
	key, err := st.b.Key("wg")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(st.b.Dirs.Image(key)); err == nil {
		t.Error("its folder is there")
	}
}

// An image of more layers than a slim VM stacks is refused before
// anything is built, naming the most, and one of as many isn't; nor is a
// legacy image or one on a --from base, which have no such limit.
func TestLayersMax(t *testing.T) {
	st := newSlimTest(t)
	var names []string
	for i := range state.MaxLayers + 1 {
		n := fmt.Sprintf("l%02d", i)
		names = append(names, n)
		write(t, filepath.Join(st.b.Dirs.Layers(), n+".sh"), "#!/bin/bash\n")
	}
	most, over := image.Name(strings.Join(names[:state.MaxLayers], "+")), image.Name(strings.Join(names, "+"))
	if err := (Names{st.b}).Check(most); err != nil {
		t.Errorf("%d layers: %v", state.MaxLayers, err)
	}
	want := "layers_too_many image=" + over.String() + " layers=17 max=16"
	if err := (Builds{st.b}).Build(t.Context(), over); msg.NamesOf(err) != want {
		t.Errorf("%d layers: %q, want %q", len(names), msg.NamesOf(err), want)
	}
	if m := st.f.Methods(); slices.Contains(m, "BuildImage") {
		t.Errorf("built: %v", m)
	}
	st.b.From = "debian:13"
	if err := (Names{st.b}).Check(over); err != nil {
		t.Errorf("on a --from base: %v", err)
	}
	st.b.From, st.b.Layout = "", state.LegacyLayout
	if err := (Names{st.b}).Check(over); err != nil {
		t.Errorf("legacy: %v", err)
	}
}

// A built slim layer whose base the backend has no more gets it built
// again, as the layer's VMs are made from it.
func TestSlimLayerBaseGone(t *testing.T) {
	st := newSlimTest(t)
	write(t, filepath.Join(st.b.Dirs.Layers(), "wg.sh"), "#!/bin/bash\necho wg\n")
	builtLayers(t, st, "wg")
	c, err := st.b.Chain("wg")
	if err != nil {
		t.Fatal(err)
	}
	st.f.ImageKeys = []string{c.Key()}
	if err := (Builds{st.b}).Build(t.Context(), "wg"); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if !slices.Contains(st.f.ImageKeys, c[0].Key) {
		t.Errorf("no base: %v", st.f.ImageKeys)
	}
	if spec := lastSpec(t, st.f); spec.Key != c[0].Key {
		t.Errorf("built %s last, not base", spec.Image)
	}
}

// A slim layer's file is in devvm's own folder, whatever folder the
// backend keeps its VMs in this run, so it isn't deleted under a VM that
// another run's is for: the backend, which refuses for its own, doesn't
// see that one. A VM that's here is the backend's to refuse for, and one
// on another layer asks nothing.
func TestLayerUsedElsewhere(t *testing.T) {
	st := newSlimTest(t)
	write(t, filepath.Join(st.b.Dirs.Layers(), "wg.sh"), "#!/bin/bash\necho wg\n")
	key := builtLayers(t, st, "wg")[0]
	write(t, st.b.Dirs.SlimLayers(key), "the layers")
	vm := func(name vmname.VM, at, chain string) {
		t.Helper()
		s, err := state.New(st.b.Dirs, name)
		if err != nil {
			t.Fatal(err)
		}
		s.Image, s.Chain, s.Layout, s.Backend, s.BackendAt, s.Dir = "wg", chain, state.SlimLayout, st.f.Name(), at, "/p"
		s.Created = time.Now()
		if err := s.Create(t.Context(), func(*state.VM) error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
	vm("devvm-here-0123456789abcd", "", "base=1 wg="+key)
	vm("devvm-other-0123456789abce", "elsewhere", "base=1 docker=2")
	images := Images{st.b}
	if err := (slimLayers{st.b}).unusedElsewhere(key); err != nil {
		t.Errorf("with none elsewhere: %v", msg.NamesOf(err))
	}
	vm("devvm-away-0123456789abcf", "elsewhere", "base=1 wg="+key+" wg+top=3")
	want := "layer_in_use image=wg key=" + key + " vms=devvm-away-0123456789abcf"
	if err := images.DeleteKey(t.Context(), key); msg.NamesOf(err) != want {
		t.Errorf("got %q, want %q", msg.NamesOf(err), want)
	}
	if slices.Contains(st.f.Methods(), "DeleteImage") {
		t.Error("asked the backend to delete it")
	}
}

// A slim base's root is in devvm's own folder too, so base isn't deleted
// under a VM another run's folder has.
func TestBaseUsedElsewhere(t *testing.T) {
	st := newSlimTest(t)
	st.f.SlimOut = st.s.Out(st.out)
	if err := (Builds{st.b}).Build(t.Context(), image.Base); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	key, err := st.b.Key(image.Base)
	if err != nil {
		t.Fatal(err)
	}
	const away = vmname.VM("devvm-away-0123456789abcf")
	s, err := state.New(st.b.Dirs, away)
	if err != nil {
		t.Fatal(err)
	}
	s.Image, s.Chain, s.Layout, s.Backend, s.BackendAt, s.Dir = "base", "base="+key, state.SlimLayout, st.f.Name(), "elsewhere", "/p"
	s.Created = time.Now()
	if err := s.Create(t.Context(), func(*state.VM) error { return nil }); err != nil {
		t.Fatal(err)
	}
	want := "base_in_use key=" + key + " vms=" + away.String()
	if err := (Images{st.b}).DeleteKey(t.Context(), key); msg.NamesOf(err) != want || slices.Contains(st.f.Methods(), "DeleteImage") {
		t.Errorf("got %q, want %q, and nothing deleted", msg.NamesOf(err), want)
	}
	// This home's VM of it gone, its build here fails: the mark says so, the
	// other home's record and root stay, and gc's deletion takes the VM
	// alone.
	st.f.ImageKeys = []string{key}
	if err := (imageMarks{st.b}).begin(t.Context(), key, false); err != nil {
		t.Fatal(err)
	}
	imgs, err := Images{st.b}.List(t.Context())
	if err != nil || len(imgs) != 1 || imgs[0].Name != "" {
		t.Errorf("listed %+v, %v; want one unfinished", imgs, err)
	}
	if err := (Images{st.b}).DeleteKey(t.Context(), key); err != nil || !slices.Contains(st.f.Methods(), "DeleteUnfinished") {
		t.Errorf("what it left: %v", msg.NamesOf(err))
	}
	if cut, err := (imageMarks{st.b}).cutShort(key); err != nil || cut || !isThere(st.b.Dirs.SlimRoot(key)) || !isThere(st.b.Dirs.ImageRecord(key)) {
		t.Errorf("still marked %v, %v, or the other home's root or record went", cut, err)
	}
}

// A base's build that fails under a finished layer, the base's VM lost, is
// never taken for base: the layer's next use builds it again in its place,
// whether or not a VM is on the layer, and the record stays throughout.
func TestBaseFailsUnderLayer(t *testing.T) {
	st := newSlimTest(t)
	st.f.SlimOut = st.s.Out(st.out)
	write(t, filepath.Join(st.b.Dirs.Layers(), "wg.sh"), "#!/bin/bash\necho wg\n")
	layer := builtLayers(t, st, "wg")[0]
	c, err := st.b.Chain("wg")
	if err != nil {
		t.Fatal(err)
	}
	base := c[0].Key
	st.f.ImageKeys = []string{layer}
	st.f.Errs = map[string]error{"BuildImage": errors.New("it fails")}
	if err := (Builds{st.b}).Build(t.Context(), "wg"); err == nil {
		t.Fatal("base built")
	}
	if !isThere(st.b.Dirs.ImageRecord(base)) {
		t.Error("base's record went")
	}
	st.f.Errs, st.f.ImageKeys = nil, []string{layer, base} // its build VM, kept
	if err := (Builds{st.b}).Build(t.Context(), "wg"); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if spec := lastSpec(t, st.f); spec.Key != base || !slices.Contains(st.f.Methods(), "DeleteUnfinished") {
		t.Errorf("built %s last; %v", spec.Image, st.f.Methods())
	}
	if done, _, err := (Builds{st.b}).built(t.Context(), base); err != nil || !done {
		t.Errorf("base isn't built: %v", err)
	}
}

// A slim base that the backend lost is listed once it's stale, and can be
// deleted by its key, which takes its files. While it's current it isn't,
// as its next use builds it again in its place.
func TestLostBaseListed(t *testing.T) {
	st := newSlimTest(t)
	st.f.SlimOut = st.s.Out(st.out)
	if err := (Builds{st.b}).Build(t.Context(), image.Base); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	now, err := st.b.Key(image.Base)
	if err != nil {
		t.Fatal(err)
	}
	st.f.ImageKeys = nil
	const old = "0123456789ab"
	rec := record(t, st.b, now)
	rec.Chain = "base=" + old
	if err := state.WriteImage(st.b.Dirs, old, rec); err != nil {
		t.Fatal(err)
	}
	write(t, st.b.Dirs.SlimRoot(old), "root")
	imgs, err := Images{st.b}.List(t.Context())
	if err != nil || len(imgs) != 1 || imgs[0].Key != old || imgs[0].Current || imgs[0].Name != "base" {
		t.Fatalf("listed %+v, %v", imgs, err)
	}
	if ls, err := (Images{st.b}).Listing(t.Context()); err != nil || len(ls) != 1 || ls[0].State != StateStale || !ls[0].Sized {
		t.Errorf("the listing: %+v, %v", ls, err)
	}
	// A build in its place that was interrupted left its mark and no VM.
	if err := (imageMarks{st.b}).begin(t.Context(), old, false); err != nil {
		t.Fatal(err)
	}
	if err := (Images{st.b}).Delete(t.Context(), []string{old}); err != nil || isThere(st.b.Dirs.Image(old)) {
		t.Errorf("deleting it: %v", msg.NamesOf(err))
	}
	if said := st.said.Names(); said[len(said)-1] != "deleted_image image=base key="+old {
		t.Errorf("said %q", said)
	}
	// Files that a build or a download kept, ending before the record.
	write(t, st.b.Dirs.SlimRoot(old), "root")
	if imgs, err := (Images{st.b}).List(t.Context()); err != nil || len(imgs) != 1 || imgs[0].Key != old || imgs[0].Name != "" {
		t.Errorf("with no record: listed %+v, %v", imgs, err)
	}
}

// What a cut-short build left of an image with a record is deleted, and
// called an unfinished build, not the image. A legacy image's is kept by
// the disks that read it, as another build gives other bytes.
func TestDeleteCutShort(t *testing.T) {
	st := newSlimTest(t)
	const old = "0123456789ab"
	if err := state.WriteImage(st.b.Dirs, old, state.Image{Name: "base", Chain: "base=" + old, Layout: state.SlimLayout}); err != nil {
		t.Fatal(err)
	}
	for _, slim := range []bool{false, true} {
		if slim {
			write(t, st.b.Dirs.SlimRoot(old), "root")
		}
		st.f.ImageKeys = []string{old}
		if err := (imageMarks{st.b}).begin(t.Context(), old, false); err != nil {
			t.Fatal(err)
		}
		if err := (Images{st.b}).Delete(t.Context(), []string{old}); err != nil {
			t.Fatal(msg.NamesOf(err))
		}
		if said := st.said.Names(); said[len(said)-1] != "deleted_unfinished_build key="+old || !isThere(st.b.Dirs.ImageRecord(old)) {
			t.Errorf("slim %v: said %q", slim, said)
		}
		calls := st.f.Calls()
		last := calls[slices.IndexFunc(calls, func(c backendtest.Call) bool { return c.Method == "DeleteUnfinished" }):]
		if got := last[len(last)-1]; len(got.Args) != 2 || got.Args[1] != slim {
			t.Errorf("slim %v: %+v", slim, got)
		}
	}
}

// A build's start takes away the marks of images the backend doesn't have,
// and keeps those of one it has and of one being built.
func TestMarksSwept(t *testing.T) {
	st := newSlimTest(t)
	m := imageMarks{st.b}
	const gone, half, building, next = "0123456789a1", "0123456789a2", "0123456789a3", "0123456789a4"
	for _, key := range []string{gone, half, building} {
		mark, err := m.path(key)
		if err != nil {
			t.Fatal(err)
		}
		write(t, mark, "")
	}
	st.f.ImageKeys = []string{half}
	lock, err := state.ImageLock(st.b.Dirs, building)
	if err != nil {
		t.Fatal(err)
	}
	unlock, ok, err := platform.TryLockFile(lock)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	defer unlock()
	if err := m.begin(t.Context(), next, false); err != nil {
		t.Fatal(err)
	}
	got, err := state.MarkedImages(st.b.Dirs, backend.HomeOf(st.f))
	if err != nil || !slices.Equal(got, []string{half, building, next}) {
		t.Errorf("marks left %v, %v", got, err)
	}
}

// The build VM that a failed build of a layer kept in this home, once
// another home's devvm has built the layer, goes at the layer's next use
// and at gc's DeleteLeft, and the layer stays. One that can't be deleted
// fails neither the use nor loses its mark, a mark with no VM goes in
// silence, and a layer being built is left alone, as is one with no
// record.
func TestLayerLeftElsewhere(t *testing.T) {
	st := newSlimTest(t)
	write(t, filepath.Join(st.b.Dirs.Layers(), "wg.sh"), "#!/bin/bash\necho wg\n")
	key := builtLayers(t, st, "wg")[0]
	vm := vmname.VM(vmname.ImagePrefix + key)
	write(t, st.b.Dirs.SlimLayers(key), "layers") // which the fake doesn't keep
	m := imageMarks{st.b}
	path, err := m.path(key)
	if err != nil {
		t.Fatal(err)
	}
	if isThere(path) {
		t.Fatal("a build that finished left its mark")
	}
	deletes := func() (n int) {
		for _, name := range st.f.Methods() {
			if name == "DeleteUnfinished" {
				n++
			}
		}
		return n
	}
	left := func() {
		write(t, path, "")
		st.f.Instances = map[vmname.VM]backend.Instance{vm: {Name: vm}}
	}
	use := func() {
		t.Helper()
		if err := (Builds{st.b}).Build(t.Context(), "wg"); err != nil {
			t.Fatal(msg.NamesOf(err))
		}
		// The fake drops the key, where a real one has the layer's file.
		if !slices.Contains(st.f.ImageKeys, key) {
			st.f.ImageKeys = append(st.f.ImageKeys, key)
		}
	}
	said := "deleted_unfinished_build key=" + key

	left()
	st.f.Errs = map[string]error{"DeleteUnfinished": errors.New("it fails")}
	use()
	if !isThere(path) || slices.Contains(st.said.Names(), said) {
		t.Errorf("the deletion failed: marked %v, said %q", isThere(path), st.said.Names())
	}
	st.f.Errs = nil
	use()
	if isThere(path) || deletes() != 2 || !slices.Contains(st.said.Names(), said) || !isThere(st.b.Dirs.SlimLayers(key)) || !isThere(st.b.Dirs.ImageRecord(key)) {
		t.Errorf("the next use: marked %v, %d deletions, said %q", isThere(path), deletes(), st.said.Names())
	}
	use()
	if deletes() != 2 {
		t.Error("deleted again with no mark")
	}

	left()
	lock, err := state.ImageLock(st.b.Dirs, key)
	if err != nil {
		t.Fatal(err)
	}
	unlock, ok, err := platform.TryLockFile(lock)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	if keys, err := (Images{st.b}).DeleteLeft(t.Context()); err != nil || len(keys) != 0 || !isThere(path) {
		t.Errorf("while it's being built: %q, %v", keys, err)
	}
	unlock()
	if keys, err := (Images{st.b}).DeleteLeft(t.Context()); err != nil || !slices.Equal(keys, []string{key}) || isThere(path) {
		t.Errorf("gc: %q, %v", keys, err)
	}
	write(t, path, "")
	st.f.Instances = nil
	if keys, err := (Images{st.b}).DeleteLeft(t.Context()); err != nil || len(keys) != 0 || isThere(path) || deletes() != 3 {
		t.Errorf("a mark with no VM: %q, %v", keys, err)
	}
	left()
	if err := os.Remove(st.b.Dirs.ImageRecord(key)); err != nil {
		t.Fatal(err)
	}
	if keys, err := (Images{st.b}).DeleteLeft(t.Context()); err != nil || len(keys) != 0 || !isThere(path) || deletes() != 3 {
		t.Errorf("with no record: %q, %v", keys, err)
	}
}

// Any other marked image is a VM in this home, base or a legacy layer, so
// gc's DeleteLeft never deletes it, though it has a record: what's left of
// it is listed and asked about.
func TestDeleteLeftLayersOnly(t *testing.T) {
	st := newSlimTest(t)
	const base = "0123456789ab"
	if err := state.WriteImage(st.b.Dirs, base, state.Image{Name: "base", Chain: "base=" + base, Layout: state.SlimLayout}); err != nil {
		t.Fatal(err)
	}
	vm := vmname.VM(vmname.ImagePrefix + base)
	st.f.ImageKeys, st.f.Instances = []string{base}, map[vmname.VM]backend.Instance{vm: {Name: vm}}
	m := imageMarks{st.b}
	if err := m.begin(t.Context(), base, false); err != nil {
		t.Fatal(err)
	}
	keys, err := Images{st.b}.DeleteLeft(t.Context())
	if err != nil || len(keys) != 0 || slices.Contains(st.f.Methods(), "DeleteUnfinished") {
		t.Errorf("deleted %q, %v; calls %v", keys, err, st.f.Methods())
	}
	if cut, err := m.cutShort(base); err != nil || !cut {
		t.Errorf("its mark went: %v", err)
	}
}

// cleanupDeletes is a backend that notes whether each DeleteUnfinished got
// a context that no Ctrl+C ends, nor reaches the commands of.
type cleanupDeletes struct {
	backend.Backend
	kept []bool
}

func (b *cleanupDeletes) DeleteUnfinished(ctx context.Context, key string, cut bool) error {
	cmd := &exec.Cmd{}
	platform.KeepInCleanup(ctx, cmd)
	b.kept = append(b.kept, ctx.Err() == nil && cmd.SysProcAttr != nil && cmd.SysProcAttr.Setpgid)
	return b.Backend.DeleteUnfinished(ctx, key, cut)
}

// A layer's VM that gc can't delete doesn't keep the others', and a Ctrl+C
// ends no deletion part-way, but starts no other.
func TestDeleteLeftGoesOn(t *testing.T) {
	st := newSlimTest(t)
	deletes := &cleanupDeletes{Backend: st.f}
	st.b.Backend = deletes
	st.f.Instances = map[vmname.VM]backend.Instance{}
	keys := []string{"0123456789a1", "0123456789a2"}
	for _, key := range keys {
		if err := state.WriteImage(st.b.Dirs, key, state.Image{Name: "wg", Chain: "base=0123456789ab wg=" + key, Layout: state.SlimLayout}); err != nil {
			t.Fatal(err)
		}
		write(t, st.b.Dirs.SlimLayers(key), "layers")
		mark, err := imageMarks{st.b}.path(key)
		if err != nil {
			t.Fatal(err)
		}
		write(t, mark, "")
		vm := vmname.VM(vmname.ImagePrefix + key)
		st.f.Instances[vm] = backend.Instance{Name: vm}
	}
	st.f.Errs = map[string]error{"DeleteUnfinished": errors.New("it fails")}
	got, err := Images{st.b}.DeleteLeft(t.Context())
	if err == nil || !strings.Contains(err.Error(), keys[0]) || !strings.Contains(err.Error(), keys[1]) || len(got) != 0 || len(deletes.kept) != 2 {
		t.Errorf("both fail: %q, %v, %d deletions", got, err, len(deletes.kept))
	}
	st.f.Errs, deletes.kept = nil, nil
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	st.f.OnCall = func(method string) {
		if method == "Inspect" {
			cancel()
		}
	}
	got, err = Images{st.b}.DeleteLeft(ctx)
	if !errors.Is(err, context.Canceled) || !slices.Equal(got, keys[:1]) || !slices.Equal(deletes.kept, []bool{true}) {
		t.Errorf("a Ctrl+C at the first: %q, %v, deletions kept from it %v", got, err, deletes.kept)
	}
}

// While the sweep asks the backend, it holds the lock of each mark it may
// delete, so a build of that image can't start and mark it meanwhile, and
// it lets each go once it's done.
func TestMarksSweptLocked(t *testing.T) {
	st := newSlimTest(t)
	m := imageMarks{st.b}
	const gone, next = "0123456789a1", "0123456789a4"
	mark, err := m.path(gone)
	if err != nil {
		t.Fatal(err)
	}
	write(t, mark, "")
	lock, err := state.ImageLock(st.b.Dirs, gone)
	if err != nil {
		t.Fatal(err)
	}
	asked := false
	st.f.OnCall = func(method string) {
		if method != "Images" || asked {
			return
		}
		asked = true
		unlock, ok, err := platform.TryLockFile(lock)
		if err != nil {
			t.Error(err)
		} else if ok {
			unlock()
			t.Error("a build could take the lock while the sweep asked")
		}
	}
	if err := m.begin(t.Context(), next, false); err != nil {
		t.Fatal(err)
	}
	if !asked {
		t.Fatal("the sweep never asked the backend")
	}
	unlock, ok, err := platform.TryLockFile(lock)
	if err != nil || !ok {
		t.Fatalf("the sweep kept the lock: %v, %v", ok, err)
	}
	unlock()
}

// A marked base with no record is deleted after the layer on it, as any
// base is.
func TestTargetMarkedBase(t *testing.T) {
	st := newSlimTest(t)
	const old = "0123456789ab"
	write(t, st.b.Dirs.SlimRoot(old), "root")
	st.f.ImageKeys = []string{old}
	if err := (imageMarks{st.b}).begin(t.Context(), old, false); err != nil {
		t.Fatal(err)
	}
	layer := Image{Key: "foo", Name: "foo", Chain: image.Chain{{Name: "base"}, {Name: "foo"}}}
	if got := (Images{st.b}).target(old, "base", true); got.label != "" || DeleteOrder(layer, got.img) >= 0 {
		t.Errorf("target %+v", got)
	}
}

// Deleting a base that lost its record with the layer on it deletes the
// layer first.
func TestDeleteOrderLostBase(t *testing.T) {
	imgs := []Image{{Key: "base", files: true}, {Key: "foo", Name: "foo", Chain: image.Chain{{Name: "base"}, {Name: "foo"}}}, {Key: "left"}}
	slices.SortStableFunc(imgs, DeleteOrder)
	if imgs[0].Key != "left" || imgs[1].Key != "foo" || imgs[2].Key != "base" {
		t.Errorf("order %+v", imgs)
	}
}

// A record left without its image never vouches for a build that fails in
// its place.
func TestStaleRecordGoes(t *testing.T) {
	st := newSlimTest(t)
	write(t, filepath.Join(st.b.Dirs.Layers(), "wg.sh"), "#!/bin/bash\necho wg\n")
	key := builtLayers(t, st, "wg")[0]
	st.f.ImageKeys = slices.DeleteFunc(st.f.ImageKeys, func(k string) bool { return k == key })
	st.f.Errs = map[string]error{"BuildImage": errors.New("it fails")}
	if err := (Builds{st.b}).Build(t.Context(), "wg"); err == nil {
		t.Fatal("it built")
	}
	if isThere(st.b.Dirs.ImageRecord(key)) {
		t.Error("the old record is there")
	}
}

// A VM's state that can't be read keeps the layers, as that VM may be on
// one in another run's folder, and says so with the file's path. A rebuild
// has built its image by then, so it warns and ends well.
func TestLayerKeptUnread(t *testing.T) {
	st := newSlimTest(t)
	write(t, filepath.Join(st.b.Dirs.Layers(), "wg.sh"), "#!/bin/bash\necho wg\n")
	key := builtLayers(t, st, "wg")[0]
	write(t, st.b.Dirs.SlimLayers(key), "the layers")
	broken := filepath.Join(st.b.Dirs.VMs(), "0123456789abcd", "vm.json")
	write(t, broken, "not json")
	want := "layer_kept_unread image=wg key=" + key + " why=" + broken + ": "
	if err := (Images{st.b}).DeleteKey(t.Context(), key); !strings.HasPrefix(msg.NamesOf(err), want) {
		t.Errorf("got %q, want %q", msg.NamesOf(err), want)
	}
	if err := (Builds{st.b}).Rebuild(t.Context(), "wg"); err != nil {
		t.Errorf("the rebuild: %v", msg.NamesOf(err))
	}
	if !slices.ContainsFunc(st.said.Names(), func(s string) bool { return strings.HasPrefix(s, want) }) {
		t.Errorf("said %q", st.said.Names())
	}
}
