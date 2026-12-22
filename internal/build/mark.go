package build

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"slices"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/state"
)

// imageMarks says which images' builds were cut short in this run's
// backend's home (state.ImageMark): a type of its own, as slimLayers is.
type imageMarks struct{ *Env }

// begin makes sure that no record vouches for the image with key before its
// build that starts now has finished, however it ends. A slim layer's image
// is a file beside its record, so a record left without it goes. Any other
// image is a VM in this run's backend's home, and gets that home's mark
// until its record is written (clear): the record stays, as another home's
// VM by that key may be whole, and layers and VMs may be on it. The marks
// of builds that left no VM here say nothing any more, and go.
func (b imageMarks) begin(ctx context.Context, key string, layer bool) error {
	if layer {
		return state.RemoveImageRecord(b.Dirs, key)
	}
	if err := b.sweep(ctx); err != nil {
		return err
	}
	mark, err := b.path(key)
	if err != nil {
		return err
	}
	return state.WriteFile(mark, nil)
}

// sweep deletes this home's marks of images the backend doesn't have,
// which an interrupted build leaves, but those being built. It holds each
// one's image lock (lockFree) from before it asks the backend until the
// mark is gone, as a build marks its image under that lock: one that
// starts meanwhile waits, and one that holds it keeps its mark.
func (b imageMarks) sweep(ctx context.Context) error {
	marked, err := state.MarkedImages(b.Dirs, backend.HomeOf(b.Backend))
	if err != nil || len(marked) == 0 {
		return err
	}
	var free []string
	for _, key := range marked {
		unlock, err := b.lockFree(key)
		if msg.IDOf(err) == "image_building" {
			continue
		} else if err != nil {
			return err
		}
		defer unlock()
		free = append(free, key)
	}
	if len(free) == 0 {
		return nil
	}
	keys, err := b.Backend.Images(ctx)
	if err != nil {
		return err
	}
	for _, key := range free {
		if slices.Contains(keys, key) {
			continue
		}
		if err := b.clear(key); err != nil {
			return err
		}
	}
	return nil
}

// path is the path of the image with key's mark.
func (b imageMarks) path(key string) (string, error) {
	return state.ImageMark(b.Dirs, key, backend.HomeOf(b.Backend))
}

// cutShort reports whether a build of the image with key, a VM, was cut
// short in this run's backend's home, or is under way.
func (b imageMarks) cutShort(key string) (bool, error) {
	mark, err := b.path(key)
	if err != nil {
		return false, err
	}
	return isThere(mark) && !isThere(b.Dirs.SlimLayers(key)), nil
}

// clear takes the mark of the image with key away, once it's recorded or
// its VM is gone.
func (b imageMarks) clear(key string) error {
	mark, err := b.path(key)
	if err != nil {
		return err
	}
	if err := os.Remove(mark); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
