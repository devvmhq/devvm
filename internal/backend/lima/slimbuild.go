package lima

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync/atomic"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/vmname"
)

// A slim layer's or a shared tool's build VM (design.md's "Layers") is a
// slim VM of its own: a clone of its base's image with an ID and disks
// named for it (slimDisks.names), made again before its start from its
// base's root, the kernel bundle its spec names and, for a layer on
// others, their stack's file; its disk grown to base's, and on Linux an
// overlay of its base's. A layer's is named as its image's instance would
// be, so a build that's cut short leaves one devvm finds as that image's.
// Its build ends with the pack (backend.TakeLayer), whose image goes in
// the layer's file (slimStacks.add), and then the VM is deleted with its
// disks, as a tool's is once it has built (delete).

// slimBuilds is what Lima does with slim build VMs, on the Lima it's part
// of: a type of its own, as slimDisks is.
type slimBuilds struct{ *Lima }

// sets is the clone's --set options and size that make vm, a build VM
// cloned from the image from, a slim build VM on stack (nil for base
// alone): its ID and disks (slimDisks.sets) and base's disk, as the slim
// base's template is the smallest disk a slim VM has. None for a legacy
// image.
func (b slimBuilds) sets(vm vmname.VM, from instance, stack *state.LayerStack) ([]string, error) {
	if _, slim := slimBaseOf(from); !slim {
		return nil, nil
	}
	sets, err := slimDisks(b).sets(vm, from, state.SlimLayout, stack)
	if err != nil {
		return nil, err
	}
	return append(sets, "--disk="+gibString(backend.BaseDiskGiB)), nil
}

// steps is how many steps a slim build VM adds to its build's count: its
// disks made again before its start (one delete and an import each, the
// layers' among them when layered, and on Linux the overlay each import is
// of) and deleted after it.
func (b slimBuilds) steps(layered bool) int {
	n := len(slimRoles(layered))
	if b.overlays() {
		n *= 2
	}
	return n + 2
}

// layerSteps is how many steps spec's build has, a slim layer's on a
// stack when layered: clone, configure and start, sudo told to keep the
// build's own variables and that taken out again (backend.Exports), each of
// its recipe's but the pack, the pack, stop and delete, its disks, and the
// layer put on the ones below it.
func (b slimBuilds) layerSteps(spec backend.ImageSpec, host backend.HostProxy, layered bool) int {
	n := 7 + len(spec.Recipe.Steps) + proxySteps(host) + b.steps(layered)
	if layered {
		n++
	}
	if !spec.Trust.None() {
		n += 2
	}
	return n
}

// cloneLayer makes a slim layer's build VM, inst, a clone of its base's
// instance in, stopped, on stack (slimBuilds.sets), on Linux an overlay of
// its base's disk, as its VMs' are.
func cloneLayer(ctx context.Context, l *Lima, spec backend.ImageSpec, in instance, stack *state.LayerStack, inst vmname.VM) error {
	sets, err := slimBuilds{l}.sets(inst, in, stack)
	if err != nil {
		return err
	}
	if sets == nil {
		return fmt.Errorf("lima: %s isn't a slim image, so the slim layer %s can't be built on it", in.Name, spec.Image)
	}
	mounts, err := shareSets(spec.Shares())
	if err != nil {
		return err
	}
	if err := (instanceLock{l, inst}).run(ctx, msg.CloningImage(image.Name(spec.Image).Parent().String()),
		l.limactl(ctx, append(layerArgs(in.Name, inst, mounts...), sets...)...), msg.VMCreateFailed(inst)); err != nil {
		return err
	}
	if l.overlays() {
		return l.overlay(ctx, in.Name, inst, spec.Layout)
	}
	return nil
}

// layerParent is the base instance and the stack that spec, a slim
// layer, builds on, its parent's. A parent that isn't there is
// image_missing, and one devvm 0.2.1 built, which no build names, isn't
// one to stack on.
func layerParent(ctx context.Context, l *Lima, spec backend.ImageSpec) (instance, *state.LayerStack, error) {
	base, stack, err := slimStacks{l}.on(spec.Parent)
	if err != nil {
		return instance{}, nil, err
	}
	if stack != nil && !exists(l.Dirs.SlimLayers(spec.Parent)) {
		return instance{}, nil, msg.ImageMissing(spec.Parent)
	}
	from, err := vmname.Image(base)
	if err != nil {
		return instance{}, nil, msg.ImageMissing(base)
	}
	in, err := l.inspect(ctx, from)
	if errors.Is(err, backend.ErrNotFound) {
		return instance{}, nil, msg.ImageMissing(base)
	} else if err != nil {
		return instance{}, nil, err
	}
	if n := len(image.Name(spec.Image).Parent().Layers()); (n == 0) != (stack == nil) {
		return instance{}, nil, fmt.Errorf("lima: %s isn't an image the slim layer %s can be stacked on", spec.Parent, spec.Image)
	}
	return in, stack, nil
}

// buildSlimLayer builds the slim layer spec in inst, a build VM of its
// own, and returns its stack: its VM made on its parent's, its recipe run,
// what it changed packed and kept (spec's Layer), the VM stopped, the
// layer's image put on the ones below it in its file, and the VM deleted.
// The VM is there until the file is, so whatever a build that's killed
// leaves has an instance or a file, and no record, and the next build, or
// gc, deletes it. A failure once the VM runs keeps it, stopped, as any
// image's build does, and an interrupt deletes what there is.
func buildSlimLayer(ctx context.Context, l *images, inst vmname.VM, spec backend.ImageSpec) (_ backend.Built, err error) {
	base, stack, err := layerParent(ctx, l.Lima, spec)
	if err != nil {
		return backend.Built{}, err
	}
	if backend.Status(base.Status) != backend.StatusStopped {
		if err := l.stop(ctx, base.Name); err != nil {
			return backend.Built{}, err
		}
	}
	host, _, err := buildUpstream(ctx, l.Company, spec.Net)
	if err != nil {
		return backend.Built{}, err
	}
	var created atomic.Bool // an interrupt's cleanups may run while this goes on
	remove, unmade := cleanUnfinished(l, spec, inst, &created, func() {
		_ = slimStacks{l.Lima}.remove(spec.Key)
		_ = os.Remove(l.Dirs.Image(spec.Key)) // only an empty folder goes
	})
	defer unmade(ctx)
	ctx = l.WithSteps(ctx, slimBuilds{l.Lima}.layerSteps(spec, host, stack != nil))
	if err := cloneLayer(ctx, l.Lima, spec, base, stack, inst); err != nil {
		return backend.Built{}, err
	}
	created.Store(true)
	defer unshareFailed(ctx, l.Lima, inst, spec, &err)
	conf, hp, proxyDone, err := buildProxy(ctx, l.Lima, inst, spec.Net)
	if err != nil {
		return backend.Built{}, err
	}
	defer proxyDone(false)
	if err := boot(ctx, &l.machines, inst, nil, spec.Kernel, conf); err != nil {
		return backend.Built{}, err
	}
	img, err := runLayer(ctx, l.Lima, inst, spec, hp)
	if err != nil {
		if ctx.Err() == nil {
			// As a slim VM is, since root in it may have written a header
			// that holds Lima's stop.
			_ = l.Stop(ctx, inst)
		}
		return backend.Built{}, err
	}
	if err := l.Stop(ctx, inst); err != nil {
		return backend.Built{}, err
	}
	proxyDone(true)
	made, err := slimStacks{l.Lima}.add(ctx, spec.Key, img, stack)
	if err != nil {
		return backend.Built{}, err
	}
	if err := l.delete(ctx, inst); err != nil {
		return backend.Built{}, err
	}
	remove()
	return backend.Built{Stack: made}, nil
}

// runLayer runs spec's recipe in inst, then its pack, whose image it
// returns as spec's Layer kept it.
func runLayer(ctx context.Context, l *Lima, inst vmname.VM, spec backend.ImageSpec, hp backend.HostProxy) (backend.LayerImage, error) {
	if err := buildScripts(ctx, l, inst, spec, hp); err != nil {
		return backend.LayerImage{}, err
	}
	defer l.StepStatus(ctx, msg.PackingLayer(spec.Image, inst))()
	return backend.TakeLayer(ctx, buildVM{l, inst}, spec)
}
