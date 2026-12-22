package build

import (
	"bufio"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/vmname"
)

// layerTake is how a slim layer's build gives back its image
// (backend.Layer's Take): one line, layerLine, and the image after it. A
// layer's script ran as root in the VM that wrote them, so it can have
// written anything. What devvm relies on it checks: the line's form, its
// key and its bounds, the image's length, and the image's first blocks,
// which are the host's to read. What's in the image is the layer's own
// business, as the script could have put anything there anyway, and the
// shim checks its key again at each boot.
type layerTake struct {
	dirs  paths.Dirs
	image string // its image's name, base+docker, for messages
	key   string
	// space checks the free space on the volume of a folder before size
	// bytes go there.
	space func(dir string, size int64) error
	file  string // the image as kept, until its backend takes it
}

// layerMax is the most a layer's image or its Docker data may take: its
// build VM's whole disk.
const layerMax = int64(backend.BaseDiskGiB) << 30

// layerLineMax is the longest line layerLine takes, its line break
// included.
const layerLineMax = len("devvm-layer ") + 12 + 2*(1+12) + 1

// layerLine is the line the pack writes before a layer's image
// (assets/slim/build.sh pack-layer): its key, the image's size and what its
// Docker data takes, each in bytes.
var layerLine = regexp.MustCompile(`^devvm-layer ([0-9a-f]{12}) ([1-9][0-9]{0,11}) (0|[1-9][0-9]{0,11})\n$`)

// take reads the pack's stream and keeps the image in the layer's folder,
// once everything about it checks out; anything else is slim_layer_refused
// and nothing is kept.
func (t *layerTake) take(r io.Reader) (backend.LayerImage, error) {
	br := bufio.NewReaderSize(r, 64<<10)
	size, seed, err := t.header(br)
	if err != nil {
		return backend.LayerImage{}, err
	}
	dir := t.dirs.Image(t.key)
	if err := state.PrivateDir(dir); err != nil {
		return backend.LayerImage{}, err
	}
	t.file = filepath.Join(dir, "layer.part")
	// One that a killed build left: its lock is this build's now.
	if err := os.Remove(t.file); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return backend.LayerImage{}, err
	}
	if err := t.space(dir, size); err != nil {
		return backend.LayerImage{}, err
	}
	sum, err := t.keep(br, size)
	if err != nil {
		return backend.LayerImage{}, err
	}
	return backend.LayerImage{File: t.file, Size: size, SHA256: sum, Seed: seed}, nil
}

// header reads the line before the image: the first thing in the stream,
// for this layer, with both sizes within layerMax.
func (t *layerTake) header(br *bufio.Reader) (size, seed int64, err error) {
	line := make([]byte, 0, layerLineMax)
	for len(line) < layerLineMax {
		b, err := br.ReadByte()
		if errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return 0, 0, err
		}
		if line = append(line, b); b == '\n' {
			break
		}
	}
	m := layerLine.FindSubmatch(line)
	if m == nil {
		return 0, 0, t.refused("it doesn't start with a layer's line: " + strconv.Quote(string(line)))
	}
	if key := string(m[1]); key != t.key {
		return 0, 0, t.refused("it's the layer " + key + ", not " + t.key)
	}
	if size, err = strconv.ParseInt(string(m[2]), 10, 64); err != nil {
		return 0, 0, t.refused(err.Error())
	}
	if seed, err = strconv.ParseInt(string(m[3]), 10, 64); err != nil {
		return 0, 0, t.refused(err.Error())
	}
	if size > layerMax || seed > layerMax {
		return 0, 0, t.refused("its image of " + string(m[2]) + " bytes, with " + string(m[3]) + " of Docker data, is larger than its build VM's disk")
	}
	return size, seed, nil
}

// keep writes the image, the size bytes left of r and nothing after them,
// into t.file, checks it and returns its SHA-256. The backend puts it on
// the disk with its stack's file, once r has ended.
func (t *layerTake) keep(r io.Reader, size int64) (string, error) {
	sum := sha256.New()
	in := &countReader{r: io.TeeReader(io.LimitReader(r, size), sum)}
	if err := writeSparse(t.file, in, size, t.refused); err != nil {
		return "", err
	}
	if in.n != size {
		return "", t.refused("it ends after " + strconv.FormatInt(in.n, 10) + " of its " + strconv.FormatInt(size, 10) + " bytes")
	}
	if n, err := io.CopyN(io.Discard, r, 1); n != 0 {
		return "", t.refused("something follows its " + strconv.FormatInt(size, 10) + " bytes")
	} else if !errors.Is(err, io.EOF) {
		return "", err
	}
	uuid := image.LayerUUID(t.key)
	if err := checkErofs(t.file, "devvm-layer", uuid[:]); err != nil {
		return "", t.refused(err.Error())
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}

// countReader counts what's read of r.
type countReader struct {
	r io.Reader
	n int64
}

func (c *countReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// discard deletes what take kept that no stack's file took, and the
// layer's folder when nothing else is in it.
func (t *layerTake) discard() {
	if t.file != "" {
		_ = os.Remove(t.file)
	}
	_ = os.Remove(t.dirs.Image(t.key)) // only an empty one goes
}

func (t *layerTake) refused(why string) error { return msg.SlimLayerRefused(t.image, t.key, why) }

// packedName is the name a layer's pack gets: the image's top layer's.
func packedName(name image.Name) string {
	layers := name.Layers()
	return layers[len(layers)-1]
}

// slimLayers is what building and deleting slim layers' images takes, on
// the Env they're built with.
type slimLayers struct{ *Env }

// build has the backend build spec, a slim layer named name, whose image
// it keeps until the backend has put it in its stack's file.
func (b slimLayers) build(ctx context.Context, spec backend.ImageSpec, name image.Name) (backend.Built, error) {
	space := backend.Space{Free: b.FreeSpace}
	t := &layerTake{
		dirs: b.Dirs, image: name.String(), key: spec.Key,
		space: func(dir string, size int64) error {
			return space.CheckDir(dir, name.String(), uint64(size)) //nolint:gosec // bounded by layerMax, and never negative
		},
	}
	spec.Layer = &backend.Layer{Take: t.take}
	defer t.discard()
	out, err := b.Backend.BuildImage(ctx, spec)
	if err == nil && out.Stack == nil {
		return out, errors.New("the backend built the slim layer " + spec.Key + " and gave no stack")
	}
	return out, err
}

// baseOf builds the base of chain, a built slim layer's, when this run's
// backend has none that's finished (built): a layer's VMs are made from its
// base's image and record, which its own don't hold, and the backend may
// have lost it, keep its VMs somewhere else in this run, or have only what
// a build that was cut short left. So a VM on the layer is refused, if at
// all, before anything of it is made or made again.
func (b slimLayers) baseOf(ctx context.Context, chain image.Chain) error {
	done, _, err := Builds(b).built(ctx, chain[0].Key)
	if err != nil || done {
		return err
	}
	return Builds(b).build(ctx, image.Base)
}

// isThere reports whether path is there, or can't be told not to be.
func isThere(path string) bool {
	_, err := os.Lstat(path)
	return !errors.Is(err, fs.ErrNotExist)
}

// unusedElsewhere refuses to delete the slim base or layer with key while
// the state of a VM that the backend keeps somewhere else than this run
// looks names it (base_in_use, layer_in_use): its root or its layers' file
// is in devvm's own folder, which every run shares, and the backend, which
// refuses for its own VMs, doesn't see those. Nothing for any other image,
// which is where its VMs are. A state that can't be read may be such a
// VM's, so it keeps the image too (layer_kept_unread).
func (b slimLayers) unusedElsewhere(key string) error {
	layer := isThere(b.Dirs.SlimLayers(key))
	if !layer && !isThere(b.Dirs.SlimRoot(key)) {
		return nil
	}
	here, isDefault := backend.LocationOf(b.Backend)
	var vms []vmname.VM
	for _, st := range state.ReadableVMs(b.Dirs) {
		at := st.BackendAt == here || st.BackendAt == "" && isDefault
		if st.Backend != b.Backend.Name() || at {
			continue
		}
		if slices.ContainsFunc(image.ParseChain(st.Chain), func(l image.Link) bool { return l.Key == key }) {
			vms = append(vms, st.Name())
		}
	}
	// Read after the states that can be, so one that breaks meanwhile counts.
	_, unread := state.VMNames(b.Dirs)
	if len(vms) == 0 && unread == nil {
		return nil
	}
	rec, rerr := state.ReadImage(b.Dirs, key)
	name := cmp.Or(rec.Name, key)
	file, on := b.Dirs.ImageRecord(key), vmname.Join(vms, " ")
	switch {
	case len(vms) == 0:
		return msg.LayerKeptUnread(name, key, unread.Error()).Because(unread)
	case layer && rerr != nil:
		return msg.LayerRecordUnread(file, key, on).Because(rerr)
	case layer:
		return msg.LayerInUse(name, key, on)
	case rerr != nil:
		// This home's VM of base can be replaced: theirs is in another.
		return msg.BaseRecordLost(file, key, on).Because(rerr)
	}
	return msg.BaseInUse(key, on)
}

// layersMax refuses an image of more layers than a slim VM stacks
// (state.MaxLayers), before anything of it is asked or built: an image on
// a --from base, or of another layout, has no such limit.
func (b Names) layersMax(name image.Name) error {
	if n := len(name.Layers()); b.ImageLayout() == state.SlimLayout && n > state.MaxLayers {
		return msg.LayersTooMany(name.String(), strconv.Itoa(n), strconv.Itoa(state.MaxLayers))
	}
	return nil
}
