package state

import (
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/devvmhq/devvm/internal/baseindex"
)

// MaxLayers is how many layers one image can stack: the mount points base's
// root ships for them (assets/slim/install.sh), and what the shim takes from
// the kernel's command line.
const MaxLayers = 16

// mib is a MiB in bytes, the unit of a layer's place in its stack's file.
const mib = 1 << 20

// StackForm is how a slim layer's image's file holds the layers below its
// own.
type StackForm string

const (
	// StackImage is a bottom layer's file: its own image alone.
	StackImage StackForm = "image"
	// StackClone is its parent's file cloned, sharing its blocks, with the
	// layer's image after it. It reads nothing of its parent's file.
	StackClone StackForm = "clone"
	// StackCopy is as StackClone, with the parent's bytes copied, on a
	// volume that makes no clones.
	StackCopy StackForm = "copy"
	// StackOverlay is a qcow2 overlay of its parent's file that holds the
	// layer's image alone, and reads the rest through its parent's.
	StackOverlay StackForm = "overlay"
)

// LayerStack is a slim layer's image's file (paths.Dirs' SlimLayers): the
// images of the layers it's built on, then its own, each at a whole MiB. No
// file is ever written again once it's made, so a layer keeps its place in
// every stack above it.
type LayerStack struct {
	Form StackForm `json:"form"`
	// Parent is the key of the image whose file an overlay reads: "" for
	// any other form.
	Parent string `json:"parent,omitempty"`
	// Layers are its layers, the bottom one first and its own last.
	Layers []StackLayer `json:"layers"`
}

// StackLayer is one layer in a stack's file.
type StackLayer struct {
	Key    string `json:"key"`
	Offset int64  `json:"offset"` // in bytes, whole MiB
	Size   int64  `json:"size"`   // in bytes
	// SHA256 is its image's, in hex: two builds of one key give other
	// bytes, and a VM made on one can't go on the other.
	SHA256 string `json:"sha256"`
	// Seed is what its Docker data takes on a VM's disk, in bytes, as its
	// build VM said: 0 for a layer that brings none. It only sets how small
	// a VM's disk can be.
	Seed int64 `json:"seed,omitempty"`
}

// WholeMiB rounds n up to a whole MiB: where the next layer starts in a
// stack's file, and how a layer's size is named to the shim.
func WholeMiB(n int64) int64 { return (n + mib - 1) / mib * mib }

// Own is the layer the stack's image adds, its top one.
func (s LayerStack) Own() StackLayer { return s.Layers[len(s.Layers)-1] }

// End is the stack's file's length: its own layer's end.
func (s LayerStack) End() int64 { return s.Own().Offset + s.Own().Size }

// Seed is what the Docker data a new VM on the stack gets takes, in bytes:
// the topmost layer's that brings any, as a layer's starts from its
// parents' and holds it.
func (s LayerStack) Seed() int64 {
	for i := len(s.Layers) - 1; i >= 0; i-- {
		if s.Layers[i].Seed > 0 {
			return s.Layers[i].Seed
		}
	}
	return 0
}

// Cmdline names the stack as the kernel's command line has it
// (devvm.layers=), top first: <key>@<offset>+<size>, in MiB, a size rounded
// up.
func (s LayerStack) Cmdline() string {
	parts := make([]string, 0, len(s.Layers))
	for i := len(s.Layers) - 1; i >= 0; i-- {
		l := s.Layers[i]
		parts = append(parts, l.Key+"@"+strconv.FormatInt(l.Offset/mib, 10)+"+"+strconv.FormatInt(WholeMiB(l.Size)/mib, 10))
	}
	return strings.Join(parts, ",")
}

// Sums are its layers' SHA-256s, the bottom one's first: what a VM made on
// the stack stays on.
func (s LayerStack) Sums() []string {
	sums := make([]string, len(s.Layers))
	for i, l := range s.Layers {
		sums[i] = l.SHA256
	}
	return sums
}

// check is what's wrong with s as the stack of the image with key, nil for
// nothing: its layers are in order, each where the one before it ends, and
// its form is one devvm makes for as many.
func (s LayerStack) check(key string) error {
	if n := len(s.Layers); n == 0 || n > MaxLayers {
		return fmt.Errorf("a stack of %d layers", n)
	}
	at := int64(0)
	for _, l := range s.Layers {
		sum, err := hex.DecodeString(l.SHA256)
		switch {
		case !baseindex.IsKey(l.Key):
			return fmt.Errorf("a layer's key %q", l.Key)
		case l.Offset != at || l.Size <= 0 || l.Seed < 0:
			return fmt.Errorf("the layer %s at %d, of %d bytes", l.Key, l.Offset, l.Size)
		case err != nil || len(sum) != 32:
			return fmt.Errorf("the layer %s's SHA-256 %q", l.Key, l.SHA256)
		}
		at = WholeMiB(l.Offset + l.Size)
	}
	if s.Own().Key != key {
		return fmt.Errorf("the top layer %s", s.Own().Key)
	}
	parent := ""
	if s.Form == StackOverlay && len(s.Layers) > 1 {
		parent = s.Layers[len(s.Layers)-2].Key
	}
	switch s.Form {
	case StackImage:
		if len(s.Layers) != 1 {
			return errors.New("an image alone of more than one layer")
		}
	case StackClone, StackCopy, StackOverlay:
		if len(s.Layers) < 2 {
			return errors.New("one layer over its parent's")
		}
	default:
		return fmt.Errorf("unknown form %q", s.Form)
	}
	if s.Parent != parent {
		return fmt.Errorf("the parent %q", s.Parent)
	}
	return nil
}
