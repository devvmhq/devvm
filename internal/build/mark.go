package build

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/platform"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/vmname"
)

// imageMarks says which images' builds were cut short in this run's
// backend's home (state.ImageMark): a type of its own, as slimLayers is.
type imageMarks struct{ *Env }

// begin makes sure that no record vouches for the image with key before its
// build that starts now has finished, however it ends. A slim layer's image
// is a file beside its record, so a record left without it goes. Any other
// image is a VM in this run's backend's home, whose record stays, as
// another home's VM by that key may be whole, and layers and VMs may be on
// it. Either gets this home's mark until its record is written (clear): a
// layer's says that its build VM may still be here (deleteLeft). The marks
// of builds that left no VM here say nothing any more, and go.
func (b imageMarks) begin(ctx context.Context, key string, layer bool) error {
	if layer {
		if err := state.RemoveImageRecord(b.Dirs, key); err != nil {
			return err
		}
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

// deleteLeft deletes the build VM that a failed build of the slim layer
// with key kept in this run's backend's home, for inspection, once a devvm
// with another home has built the layer: its file and record are in
// devvm's folder, so the layer is built here too, and no build here would
// replace the VM. It reports whether there was one, and leaves the layer
// as it is. Its caller holds the image's lock.
func (b imageMarks) deleteLeft(ctx context.Context, key string) (bool, error) {
	mark, err := b.path(key)
	if err != nil || !isThere(mark) || !isThere(b.Dirs.SlimLayers(key)) {
		return false, err
	}
	if _, err := state.ReadImage(b.Dirs, key); err != nil {
		return false, nil //nolint:nilerr // the layer isn't built: its own build, or gc, deletes all there is of it
	}
	vm, err := vmname.Image(key)
	if err != nil {
		return false, err
	}
	_, err = b.Backend.Inspect(ctx, vm)
	left := err == nil
	if left {
		// A Ctrl+C meanwhile doesn't end it part-way, as in the backend's
		// own deletion of an unfinished build.
		err = b.Backend.DeleteUnfinished(platform.AsCleanup(context.WithoutCancel(ctx)), key, false)
	} else if errors.Is(err, backend.ErrNotFound) {
		err = nil // an interrupted build's, deleted as it ended
	}
	if err != nil {
		return false, err
	}
	return left, b.clear(key)
}

// tidy is deleteLeft at the layer's use, saying what it deleted. The layer
// is whole either way, so a VM that can't be deleted is a line in the run
// log, not the use's failure, and the next use, or gc, tries again.
func (b imageMarks) tidy(ctx context.Context, key string) {
	left, err := b.deleteLeft(ctx, key)
	if err != nil {
		_, _ = fmt.Fprintf(b.LogWriter(), "devvm: deleting the build VM a failed build of %s left: %v\n", key, err)
	}
	if left {
		b.Info(msg.DeletedUnfinishedBuild(key))
	}
}

// DeleteLeft deletes the build VMs that failed builds kept in this run's
// backend's home of slim layers that are built since (imageMarks'
// deleteLeft), but one whose layer another devvm is building or deleting,
// and returns the layers' keys. One it can't delete doesn't keep it from
// the others: the error joins each one's.
func (b Images) DeleteLeft(ctx context.Context) ([]string, error) {
	marked, err := state.MarkedImages(b.Dirs, backend.HomeOf(b.Backend))
	if err != nil {
		return nil, err
	}
	var keys []string
	var errs []error
	for _, key := range marked {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		unlock, err := b.lockFree(key)
		if msg.IDOf(err) == "image_building" {
			continue
		} else if err != nil {
			errs = append(errs, err)
			continue
		}
		left, err := imageMarks(b).deleteLeft(ctx, key)
		unlock()
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", key, err))
		}
		if left {
			keys = append(keys, key)
		}
	}
	return keys, errors.Join(errs...)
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
