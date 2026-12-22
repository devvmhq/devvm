package vm

import (
	"context"
	"errors"
	"io/fs"
	"strconv"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/settings"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/vmname"
)

// A new VM's disk can't be smaller than its image's, as disks can't
// shrink. Before its image is built, the floor is its layout's base's
// (backend.MinDiskGiB, fitDisk); once it's built, the image's own, which
// a slim layer's Docker data or an older devvm's image makes larger
// (backend.Images.ImageDisk, refuseGivenDisk and fitImageDisk). Either way,
// a disk given, with --disk or typed when the VM is customized, below it is
// refused, before anything of the VM is there; a default below it is raised
// to it, saying so; and a VM made again, whose disk only grows, grows to
// it, saying so.

// fitDisk fits n's disk, the VM vm's on the parts p, to the smallest its
// image can have, by its layout (backend.MinDiskGiB), and returns that
// floor. A disk given (n.diskGiven)
// below it is refused (disk_below_image), as is a default below the
// smallest any VM can have (disk_too_small, naming the default's key); a
// default below it is raised to it, said through r unless quiet
// (disk_raised). The default, n.defaultDisk once raised, is what it fits
// again when the parts change.
func fitDisk(r msg.Reporter, vm vmname.VM, p Parts, n *newVM, quiet bool) (float64, error) {
	floor := backend.MinDiskGiB(n.builder.ImageLayout())
	if !n.diskGiven && n.defaultDisk != "" {
		n.size.Disk = n.defaultDisk
	}
	have, err := n.size.Backend()
	if err != nil {
		return 0, err
	}
	if have.DiskGiB >= floor {
		return floor, nil
	}
	least := strconv.FormatFloat(floor, 'g', -1, 64)
	switch {
	case n.size.Disk == "": // the image's
	case n.diskGiven:
		return 0, msg.DiskBelowImage(least, n.size.Disk)
	case have.DiskGiB < backend.SlimTemplateGiB:
		return 0, msg.DiskTooSmall(settings.KeyDisk, strconv.Itoa(backend.SlimTemplateGiB), strconv.Quote(n.size.Disk))
	default:
		if !quiet {
			r.Info(msg.DiskRaised(least, p.image().String(), vm, n.size.Disk))
		}
		n.defaultDisk = n.size.Disk
	}
	n.size.Disk = least
	return floor, nil
}

// belowImage is the disk in GiB of the built image whose chain's key is
// key (backend.Images.ImageDisk), and whether want is below it: a slim
// layer's with Docker data, or one an older devvm built. A disk left to
// the image's (0) never is, and an image the backend lacks is CreateVM's
// to refuse.
func belowImage(ctx context.Context, b backend.Backend, key string, want float64) (have float64, below bool, err error) {
	if want == 0 {
		return 0, false, nil
	}
	have, err = b.ImageDisk(ctx, key)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, false, nil
	}
	return have, err == nil && want < have, err
}

// refuseGivenDisk refuses a disk given for a new VM, want GiB, below its
// built image's (disk_below_image).
func refuseGivenDisk(ctx context.Context, b backend.Backend, key string, want float64) error {
	have, below, err := belowImage(ctx, b, key, want)
	if err != nil || !below {
		return err
	}
	return msg.DiskBelowImage(strconv.FormatFloat(have, 'g', -1, 64), strconv.FormatFloat(want, 'g', -1, 64))
}

// fitImageDisk raises spec's disk to its image's, img's whose chain's key
// is key, when it's below it (belowImage), said through r, disk_raised for
// a new VM and disk_grown for one made again, and st's size records it.
func fitImageDisk(ctx context.Context, r msg.Reporter, b backend.Backend, st *state.VM, img, key string, spec *backend.VMSpec, again bool) error {
	want := spec.Size.DiskGiB
	have, below, err := belowImage(ctx, b, key, want)
	if err != nil || !below {
		return err
	}
	least, asked := strconv.FormatFloat(have, 'g', -1, 64), strconv.FormatFloat(want, 'g', -1, 64)
	if again {
		r.Info(msg.DiskGrown(least, asked, img, st.Name()))
	} else {
		r.Info(msg.DiskRaised(least, img, st.Name(), asked))
	}
	spec.Size.DiskGiB = have
	return update(ctx, st, sizeSection, func(s *Size) error {
		s.Disk = least
		return nil
	})
}
