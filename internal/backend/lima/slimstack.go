package lima

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/platform"
	"github.com/devvmhq/devvm/internal/safefile"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/vmname"
)

// A slim layer's image (design.md's "Layers") is a file in its folder of
// devvm's images (paths.Dirs' SlimLayers), not an instance of Lima's: the
// images of the layers it's built on, then its own, each at a whole MiB,
// which every VM on it gets as one more disk, made again before each start
// (slimDisks). Its record says what's in it (state.LayerStack). A file is
// its parent's cloned with the layer's image after it, where the file
// system clones, so the machine stores each layer once; an overlay of its
// parent's, on Linux without clones; and on a Mac's volume without clones,
// as vz reads raw disks alone, a copy. Nothing writes one once it's made.

// slimStacks is what Lima does with slim layers' files, on the Lima it's
// part of: a type of its own, as slimDisks is.
type slimStacks struct{ *Lima }

// layersParam names a VM's stack on its kernel's command line, as the shim
// reads it (state.LayerStack's Cmdline).
const layersParam = "devvm.layers="

// layersOf is the stack in's kernel command line names, as Cmdline writes
// it, "" for none.
func layersOf(in instance) string {
	if _, ok := slimBaseOf(in); !ok {
		return ""
	}
	for _, f := range strings.Fields(in.Config.Images[0].Kernel.Cmdline) {
		if l, ok := strings.CutPrefix(f, layersParam); ok {
			return l
		}
	}
	return ""
}

// topLayer is the key of the image whose file holds the stack named as
// Cmdline writes it: its top layer's, "" for none.
func topLayer(layers string) string {
	key, _, _ := strings.Cut(layers, "@")
	if !image.IsKey(key) {
		return ""
	}
	return key
}

// on is what a VM or a build VM on the slim image with key starts from:
// the key of its base's image, whose instance it's a clone of, and its
// stack, nil on base itself. A slim layer that devvm 0.2.1 built has no
// stack: its image is an instance, as base's is, and the key is its own.
func (s slimStacks) on(key string) (base string, stack *state.LayerStack, err error) {
	rec, err := state.ReadImage(s.Dirs, key)
	if errors.Is(err, fs.ErrNotExist) {
		return key, nil, nil
	} else if err != nil {
		return "", nil, err
	}
	if rec.Stack == nil {
		return key, nil, nil
	}
	chain := image.ParseChain(rec.Chain)
	if len(chain) != len(rec.Stack.Layers)+1 {
		return "", nil, fmt.Errorf("lima: the image %s has %d layers on base, and its stack %d", key, len(chain)-1, len(rec.Stack.Layers))
	}
	return chain[0].Key, rec.Stack, nil
}

// add puts img, the own image of the slim layer with key, on its parent's
// stack, parent (nil for base), in the layer's file, and returns its stack.
// The file is whole and on the disk before it has its name, so a build cut
// short leaves none.
func (s slimStacks) add(ctx context.Context, key string, img backend.LayerImage, parent *state.LayerStack) (*state.LayerStack, error) {
	own := state.StackLayer{Key: key, Size: img.Size, SHA256: img.SHA256, Seed: img.Seed}
	to := s.Dirs.SlimLayers(key)
	if parent == nil {
		if err := state.PlaceReadOnly(img.File, to); err != nil {
			return nil, err
		}
		return &state.LayerStack{Form: state.StackImage, Layers: []state.StackLayer{own}}, nil
	}
	release, err := s.keep(ctx, parent)
	if err != nil {
		return nil, err
	}
	defer release()
	defer s.StepStatus(ctx, msg.StackingLayer(key))()
	own.Offset = state.WholeMiB(parent.End())
	st := &state.LayerStack{Layers: append(slices.Clone(parent.Layers), own)}
	below := s.Dirs.SlimLayers(parent.Own().Key)
	tmp := filepath.Join(filepath.Dir(to), "layers.part")
	if err := os.Remove(tmp); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	// The image is written again here, beside the one its build gave back.
	if err := s.room(tmp, key, own.Size); err != nil {
		return nil, err
	}
	defer func() { _ = os.Remove(tmp) }()
	if st.Form, err = s.under(parent, own, below, tmp); err != nil {
		return nil, err
	}
	if st.Form == state.StackOverlay {
		st.Parent = parent.Own().Key
		err = s.overlaid(ctx, st, parent, img.File, below, tmp)
	} else {
		err = appended(img.File, tmp, own)
	}
	if err != nil {
		return nil, err
	}
	if err := state.PlaceReadOnly(tmp, to); err != nil {
		return nil, err
	}
	return st, os.Remove(img.File)
}

// keep holds the lock of the image of parent, shared, while a layer is put
// on it, so no devvm deletes it (image_building) until the layer's file has
// its name, which keeps the parent from then on where it's an overlay of
// its (users). A parent that isn't the one the layer's build started on is
// refused (image_missing): a devvm with another Lima home doesn't see the
// build VM that keeps the parent, so it can delete it during the build, and
// build other bytes under its key. It isn't held for the whole build, as
// the build of another layer on the parent would wait for all of it.
func (s slimStacks) keep(ctx context.Context, parent *state.LayerStack) (release func(), err error) {
	key := parent.Own().Key
	lock, err := state.ImageLock(s.Dirs, key)
	if err != nil {
		return nil, err
	}
	release, err = platform.LockFileShared(ctx, lock, msg.Waiting(s.Status, msg.ImageBuildWaiting(s.nameOf(key))))
	if err != nil {
		return nil, err
	}
	_, now, err := s.on(key)
	if err == nil && (now == nil || !slices.Equal(now.Sums(), parent.Sums()) || !exists(s.Dirs.SlimLayers(key))) {
		err = msg.ImageMissing(key)
	}
	if err != nil {
		release()
		return nil, err
	}
	return release, nil
}

// under makes tmp hold the layers of parent, whose file is below, and says
// how: a clone; on a Mac, where the file system makes none, a copy, said
// once; and on Linux an overlay, which overlaid makes, as it is for a
// parent that's one, since a clone of an overlay's file can't be added to.
// A copy needs room for the parent's layers beside own's.
func (s slimStacks) under(parent *state.LayerStack, own state.StackLayer, below, tmp string) (state.StackForm, error) {
	if parent.Form != state.StackOverlay {
		if err := s.reflink(below, tmp); err == nil {
			return state.StackClone, nil
		}
	}
	if s.overlays() {
		return state.StackOverlay, nil
	}
	s.warnNoClones()
	if err := s.room(tmp, own.Key, parent.End()+own.Size); err != nil {
		return "", err
	}
	return state.StackCopy, platform.CloneFile(below, tmp, 0o600)
}

// room refuses to write size bytes of the layer with key at path, in its
// folder, on a volume with less free (disk_low).
func (s slimStacks) room(path, key string, size int64) error {
	return backend.Space{Free: s.FreeSpace}.CheckDir(filepath.Dir(path), vmname.ImagePrefix+key, uint64(size)) //nolint:gosec // sizes checked as the layers were taken, never negative
}

// reflink is Reflink, or platform.Reflink, with a file that can be written.
func (s slimStacks) reflink(src, dst string) error {
	if s.Reflink != nil {
		return s.Reflink(src, dst, 0o600)
	}
	return platform.Reflink(src, dst, 0o600)
}

// warnNoClones says that the volume devvm's images are on makes no clones,
// and reports whether it makes none: on a Mac alone, where vz reads no
// other form of a shared file.
func (s slimStacks) warnNoClones() bool {
	if s.OS != "darwin" {
		return false
	}
	stat := s.StatFolder
	if stat == nil {
		stat = platform.StatFolder
	}
	dir, err := filepath.EvalSymlinks(s.Dirs.Images())
	if err != nil {
		return false
	}
	st, err := stat(dir)
	if err != nil || st.Clones {
		return false
	}
	s.Warn(msg.SlimVolumeNoClones(st.Mount))
	return true
}

// appended writes the image in from at own's place in the stack's file
// tmp, which holds the layers below it.
func appended(from, tmp string, own state.StackLayer) error {
	in, err := os.Open(from) //nolint:forbidigo,gosec // an image's file in devvm's images folder
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(tmp, os.O_WRONLY, 0) //nolint:forbidigo,gosec // devvm's new file, in its own folder
	if err != nil {
		return err
	}
	n, err := io.Copy(io.NewOffsetWriter(out, own.Offset), in)
	if err == nil && n != own.Size {
		err = fmt.Errorf("lima: the layer %s's image is %d bytes, not %d", own.Key, n, own.Size)
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return err
}

// overlaid makes tmp a qcow2 overlay of below, the file of the parent's
// stack, with the image in from at its place in st and nothing else of its
// own: its header is devvm's, and the image reaches its data alone.
func (s slimStacks) overlaid(ctx context.Context, st, parent *state.LayerStack, from, below, tmp string) error {
	own := st.Own()
	for _, args := range [][]string{
		{"create", "-q", "-f", "qcow2", "-b", below, "-F", stackFormat(parent), tmp, fmt.Sprint(st.End())},
		{
			"convert", "-n", "-f", "raw", from, "--target-image-opts",
			fmt.Sprintf("driver=raw,offset=%d,size=%d,file.driver=qcow2,file.file.driver=file,file.file.filename=%s", own.Offset, own.Size, optValue(tmp)),
		},
	} {
		if err := s.Runner.Run(ctx, msg.M{}, qemuImg(ctx, args...)); err != nil {
			return backend.Logged(msg.StackingLayerFailed(own.Key))
		}
	}
	return nil
}

// optValue is v as a value in QEMU's options, where a comma is doubled.
func optValue(v string) string { return strings.ReplaceAll(v, ",", ",,") }

// stackFormat is the disk format of a stack's file, as QEMU names it.
func stackFormat(s *state.LayerStack) string {
	if s.Form == state.StackOverlay {
		return "qcow2"
	}
	return "raw"
}

// nameOf is the name of the image with key, as its record has it, or the
// key when it has none that reads.
func (s slimStacks) nameOf(key string) string {
	if rec, err := state.ReadImage(s.Dirs, key); err == nil {
		return rec.Name
	}
	return key
}

// refused is why vm can't start on its layers, the image with key's.
func (s slimStacks) refused(vm vmname.VM, key, why string) error {
	return msg.SlimVMLayersRefused(s.Dirs.SlimLayers(key), s.nameOf(key), vm, why)
}

// source checks the file that holds vm's stack, layers (layersOf), before
// a start makes its layers disk from it, and returns it with its format.
// The file's record must name the stack the VM boots, a raw file must hold
// all of it behind a zero head, and an overlay must be devvm's own, of the
// files its record and its parents' name, down to a raw one.
func (s slimStacks) source(ctx context.Context, vm vmname.VM, layers string) (file, format string, err error) {
	key := topLayer(layers)
	file = s.Dirs.SlimLayers(key)
	if !exists(file) {
		return "", "", s.refused(vm, key, "it isn't there")
	}
	rec, err := state.ReadImage(s.Dirs, key)
	if err != nil {
		return "", "", s.refused(vm, key, err.Error())
	}
	if rec.Stack == nil || rec.Stack.Cmdline() != layers {
		return "", "", s.refused(vm, key, "it holds other layers")
	}
	if why, err := s.sound(ctx, rec.Stack); err != nil {
		return "", "", err
	} else if why != "" {
		return "", "", s.refused(vm, key, why)
	}
	return file, stackFormat(rec.Stack), nil
}

// sound is what's wrong with the file of st, and with each file it reads,
// "" for nothing.
func (s slimStacks) sound(ctx context.Context, st *state.LayerStack) (why string, err error) {
	for {
		file := s.Dirs.SlimLayers(st.Own().Key)
		if !exists(file) {
			return file + " isn't there", nil
		}
		if st.Form != state.StackOverlay {
			if err := backend.CheckDiskSource(file); err != nil {
				return file + ": " + err.Error(), nil //nolint:nilerr // why says so
			}
			if fi, err := os.Stat(file); err != nil || fi.Size() != st.End() {
				return file + " isn't as long as its layers", nil //nolint:nilerr // why says so
			}
			return "", nil
		}
		info, err := s.diskInfo(ctx, file)
		if err != nil {
			return "", err
		}
		rec, err := state.ReadImage(s.Dirs, st.Parent)
		if err != nil || rec.Stack == nil {
			return s.Dirs.ImageRecord(st.Parent) + ", of the layers below it, can't be read", nil //nolint:nilerr // why says so
		}
		below := s.Dirs.SlimLayers(st.Parent)
		if info.Format != "qcow2" || filepath.Clean(info.Backing) != below || info.BackingFormat != stackFormat(rec.Stack) {
			return fmt.Sprintf("%s is %s over %q (%s), not an overlay of %s", file, info.Format, info.Backing, info.BackingFormat, below), nil
		}
		if !slices.Equal(rec.Stack.Layers, st.Layers[:len(st.Layers)-1]) {
			return below + " holds other layers than the ones it was built on", nil
		}
		st = rec.Stack
	}
}

// keys are the slim layers whose files are in devvm's images folder, with
// a record or not.
func (s slimStacks) keys() ([]string, error) {
	entries, err := os.ReadDir(s.Dirs.Images())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	var keys []string
	for _, e := range entries {
		if image.IsKey(e.Name()) && exists(s.Dirs.SlimLayers(e.Name())) {
			keys = append(keys, e.Name())
		}
	}
	return keys, nil
}

// reads are the files of the stack whose top layer is key that a VM on it
// reads: its own, and on Linux each one an overlay is of, read from the
// files themselves, so one without a record counts too.
func (s slimStacks) reads(ctx context.Context, key string) ([]string, error) {
	var files []string
	for file := s.Dirs.SlimLayers(key); file != "" && !slices.Contains(files, file); {
		files = append(files, file)
		if !s.overlays() || !exists(file) {
			break
		}
		info, err := s.diskInfo(ctx, file)
		if err != nil {
			return nil, err
		}
		if info.Backing == "" {
			break
		}
		file = filepath.Clean(info.Backing)
	}
	return files, nil
}

// users are what needs the image with key: the VMs whose stack's files are
// its own, the build VMs among them, and the images of layers on it, which
// on base is each one whose VMs are made from its instance and boot its
// root, and on a layer each one whose file is an overlay of its.
func (s slimStacks) users(ctx context.Context, key string) (vms, images []vmname.VM, err error) {
	ins, err := s.list(ctx)
	if err != nil {
		return nil, nil, err
	}
	own := s.Dirs.SlimLayers(key)
	if exists(own) {
		for _, in := range ins {
			if err := slimDisks(s).readable(in); err != nil {
				return nil, nil, err
			}
			top := topLayer(layersOf(in))
			if top == "" {
				continue
			}
			files, err := s.reads(ctx, top)
			if err != nil {
				return nil, nil, err
			}
			if slices.Contains(files, own) {
				vms = append(vms, in.Name)
			}
		}
	}
	keys, err := s.keys()
	if err != nil {
		return nil, nil, err
	}
	for _, k := range keys {
		if k == key {
			continue
		}
		on, err := s.builtOn(ctx, k, key)
		if err != nil {
			return nil, nil, err
		}
		if !on {
			continue
		}
		name, err := vmname.Image(k)
		if err != nil {
			return nil, nil, err
		}
		images = append(images, name)
	}
	return vms, images, nil
}

// holders are what needs an image, by kind, as each is freed another way.
type holders struct {
	projects, tools []vmname.VM // project VMs, and shared tools' build VMs
	remakes         []vmname.VM // the old machines of VMs being made again
	others          []vmname.VM // any other machine, none of devvm's own
	builds, above   []string    // the keys of images being built or left unfinished, and of finished ones
}

// holdersOf sorts vms, which boot an image, and images, built on it. An
// image with no record is a build's, running or cut short, whether its VM,
// its file or both are there; a layer that devvm 0.2.1 built is a VM with a
// record.
func (s slimStacks) holdersOf(vms, images []vmname.VM) holders {
	var h holders
	for _, vm := range slices.Compact(slices.Sorted(slices.Values(slices.Concat(vms, images)))) {
		k, isImage := vm.ImageKey()
		_, isOld := vm.AsideHash()
		tools := toolsVMs()
		switch {
		case vm.IsProject():
			h.projects = append(h.projects, vm)
		case isImage && exists(s.Dirs.ImageRecord(k)):
			h.above = append(h.above, k)
		case isImage:
			h.builds = append(h.builds, k)
		case isOld:
			h.remakes = append(h.remakes, vm)
		case slices.Contains(tools[:], vm):
			h.tools = append(h.tools, vm)
		default:
			h.others = append(h.others, vm)
		}
	}
	return h
}

// inUse refuses to delete the image with key while vms boot it or images
// are built on it, with what frees it, and is nil when neither is there.
// Project VMs move off it or go (base_in_use, layer_in_use). With a record
// that can't be read, nothing new can be made on it or built in its place
// (base_record_unread, layer_record_unread), but for a base on macOS, whose
// VMs read nothing of its instance (base_record_lost). A VM whose making
// again didn't finish is finished (image_in_remake), and a shared tool's
// build ends or is cleared away (image_in_tools).
func (s slimStacks) inUse(key string, vms, images []vmname.VM) error {
	h, name := s.holdersOf(vms, images), s.nameOf(key)
	if len(h.projects) > 0 {
		return s.inProjects(name, key, h.projects)
	}
	for _, old := range h.remakes {
		for _, st := range state.ReadableVMs(s.Dirs) {
			if aside, _ := st.Name().Aside(); aside == old {
				return msg.ImageInRemake(st.Dir, name, key, st.Name())
			}
		}
		h.others = append(h.others, old)
	}
	if len(h.tools) > 0 {
		return msg.ImageInTools(name, key, vmname.Join(h.tools, " "))
	}
	if len(h.others) > 0 {
		return msg.ImageInUse(key, vmname.Join(h.others, " "))
	}
	return s.inImages(key, h)
}

// inProjects is inUse for the project VMs vms, on the base or the layer
// named name with key.
func (s slimStacks) inProjects(name, key string, vms []vmname.VM) error {
	_, err := state.ReadImage(s.Dirs, key)
	file, names := s.Dirs.ImageRecord(key), vmname.Join(vms, " ")
	switch layer := exists(s.Dirs.SlimLayers(key)); {
	case layer && err != nil:
		return msg.LayerRecordUnread(file, key, names).Because(err)
	case layer:
		return msg.LayerInUse(name, key, names)
	case !exists(s.Dirs.SlimRoot(key)): // a legacy image, or one on a --from base
		return msg.ImageInUse(key, names)
	case err == nil:
		return msg.BaseInUse(key, names)
	}
	// Its VMs' disks keep a whole instance on Linux, and nothing keeps one
	// that's gone or only partly built, which base is built again in.
	whole, werr := slimDisks(s).baseWhole(key)
	switch {
	case werr != nil:
		return werr
	case whole && s.overlays():
		return msg.BaseRecordUnread(file, key, names).Because(err)
	}
	return msg.BaseRecordLost(file, key, names).Because(err)
}

// inImages is inUse for other images: one's build ends (image_in_build),
// or what's left of it goes (image_in_unfinished), and the finished ones go
// first (image_under_others).
func (s slimStacks) inImages(key string, h holders) error {
	name, builds := s.nameOf(key), h.builds
	for _, k := range builds {
		lock, err := state.ImageLock(s.Dirs, k)
		if err != nil {
			return err
		}
		if held, err := platform.LockHeld(lock); err != nil {
			return err
		} else if held {
			return msg.ImageInBuild(k, name, key)
		}
	}
	if len(builds) > 0 {
		return msg.ImageInUnfinished(strings.Join(builds, " "), name, key)
	}
	if len(h.above) == 0 {
		return nil
	}
	above := make([]string, len(h.above))
	for i, k := range h.above {
		above[i] = s.nameOf(k) + " (" + k + ")"
	}
	return msg.ImageUnderOthers(strings.Join(above, ", "), name, key, strings.Join(h.above, " "))
}

// builtOn reports whether the layer k's image needs the image with key:
// its base's, as its record's chain has it, or one its file is an overlay
// of, as its record or the files themselves have it: a file names its
// parent's by the path this machine's data folder had when it was made.
func (s slimStacks) builtOn(ctx context.Context, k, key string) (bool, error) {
	if rec, err := state.ReadImage(s.Dirs, k); err == nil {
		if c := image.ParseChain(rec.Chain); len(c) > 0 && c[0].Key == key || rec.Stack != nil && rec.Stack.Parent == key {
			return true, nil
		}
	}
	files, err := s.reads(ctx, k)
	return slices.Contains(files, s.Dirs.SlimLayers(key)), err
}

// size is what the slim layer with key takes of this machine's disk: its
// own image, and those below it that no other image's file still counts. A
// clone shares its parent's blocks, so once the parent's image is gone,
// the lowest layer left whose file holds them counts them, the first by
// key of those as low. An overlay holds its own alone, and a copy shares
// nothing, so each counts whole.
func (s slimStacks) size(key string) int64 {
	rec, err := state.ReadImage(s.Dirs, key)
	if err != nil || rec.Stack == nil || rec.Stack.Form == state.StackOverlay || rec.Stack.Form == state.StackCopy {
		return platform.Du(s.Dirs.SlimLayers(key))
	}
	all, err := state.Images(s.Dirs)
	if err != nil {
		return platform.Du(s.Dirs.SlimLayers(key))
	}
	var n int64
	for _, l := range rec.Stack.Layers {
		if s.counts(all, l) == key {
			n += l.Size
		}
	}
	return n
}

// counts is the key of the image, of all, that counts the layer l's bytes
// (size).
func (s slimStacks) counts(all map[string]state.Image, l state.StackLayer) string {
	holder, depth := "", 0
	for k, rec := range all {
		st := rec.Stack
		if st == nil || st.Form == state.StackOverlay || st.Form == state.StackCopy || !slices.Contains(st.Layers, l) || !exists(s.Dirs.SlimLayers(k)) {
			continue
		}
		if n := len(st.Layers); holder == "" || n < depth || n == depth && k < holder {
			holder, depth = k, n
		}
	}
	return holder
}

// remove deletes the file of the slim layer with key, if it has one, and
// what a build of it that was cut short left beside it.
func (s slimStacks) remove(key string) error {
	dir := s.Dirs.Image(key)
	for _, f := range []string{s.Dirs.SlimLayers(key), filepath.Join(dir, "layers.part"), filepath.Join(dir, "layer.part")} {
		if err := os.Remove(f); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// maxCmdline caps what's read of a VM's kernel.cmdline: Linux keeps a
// kernel's command line to 2048 bytes on arm64 and x86_64.
const maxCmdline = 4096

// placeCmdline puts the kernel command line of in's config in the file
// Lima boots it from, with no edit of the config: a clone keeps its
// image's file, and one that names no layer would boot a VM on layers
// without them. A config from an image that devvm 0.2.1 made doesn't turn
// systemd's ssh sockets off, so the file does (withoutSSHSockets).
func placeCmdline(d paths.Dirs, in instance) error {
	path := filepath.Join(d.LimaVM(in.Name), "kernel.cmdline")
	want := withoutSSHSockets(in.Config.Images[0].Kernel.Cmdline)
	// In the VM's Lima folder, which its hostagent writes: never a link or
	// a FIFO, and no longer than a command line can be.
	have, err := safefile.Read(path, maxCmdline, safefile.Opts{})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if string(have) == want {
		return nil
	}
	return state.WriteFileMode(path, []byte(want), 0o644)
}
