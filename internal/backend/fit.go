package backend

import "github.com/devvmhq/devvm/internal/state"

// gib is a GiB in bytes.
const gib = 1 << 30

// Base's size, which every backend gives base: its CPUs and memory, which
// FitCPUs and FitMemory fit to the host. BaseDiskGiB is the disk a slim
// base's recipe names, which its image key and the kernel bundle's hash,
// so it stays as it was; the disk of a slim layer's build VM, which
// nothing keeps, of a shared tool's build VM and, at least, of a --from
// conversion's VM; and the disk an older devvm gave a VM that kept its
// image's size.
const (
	BaseCPUs      = 4
	BaseMemoryGiB = 8   // GiB
	BaseDiskGiB   = 100 // GiB
)

// ImageDiskGiB is the disk of a legacy base, a --from one's included, as
// devvm makes one now: a --from image's converted disk is this size
// already, and base's own writes and its layers' fit in it. A slim base's
// disk is its template's (SlimTemplateGiB).
const ImageDiskGiB = 20 // GiB

// DefaultDiskGiB is the disk a new VM gets when nothing sets one: it
// takes only the space the VM writes, and devvm size --disk grows it.
const DefaultDiskGiB = 20 // GiB

// MinDiskGiB is the smallest disk in GiB a new VM of layout can have
// before its image is built: a slim base's template (SlimTemplateGiB), or
// a legacy base's ImageDiskGiB, which its layers keep, as disks can't
// shrink. A slim layer's Docker data, or an image an older devvm built,
// can ask for more, which the VM's creation finds (Images.ImageDisk).
func MinDiskGiB(layout state.ImageLayout) float64 {
	if layout != state.SlimLayout {
		return ImageDiskGiB
	}
	return SlimTemplateGiB
}

// LayeredDiskGiB is the smallest disk in GiB of a VM on a stack of slim
// layers whose Docker data takes seed bytes, which the VM's first boot
// copies to its disk: the template, and the data in whole GiB.
func LayeredDiskGiB(seed int64) float64 {
	return SlimTemplateGiB + float64((seed+gib-1)/gib)
}

// FitCPUs is the CPUs a VM asking for want gets on a host with hostCPUs:
// want, or the host's count when it has fewer. A hostCPUs of 0 or less
// is unknown, and gives want.
func FitCPUs(want, hostCPUs int) int {
	if hostCPUs <= 0 {
		return want
	}
	return min(want, hostCPUs)
}

// FitMemory is the memory in GiB a VM asking for wantGiB gets on a host
// with hostBytes: wantGiB, or half the host's whole GiB when wantGiB
// would leave the host less than 2 GiB, as a VM asking for all of it
// doesn't start. It never exceeds MaxMemory(hostBytes).
func FitMemory(wantGiB float64, hostBytes uint64) float64 {
	h := float64(hostBytes / gib)
	if wantGiB+2 <= h {
		return wantGiB
	}
	return h / 2
}

// Fitted is got's CPUs and memory, base's as fitted to the host, when
// either is less than want's, base's own; zero when the host gave base
// all it asks for.
func Fitted(want, got Size) Size {
	if got.CPUs < want.CPUs || got.MemoryGiB < want.MemoryGiB {
		return Size{CPUs: got.CPUs, MemoryGiB: got.MemoryGiB}
	}
	return Size{}
}

// MaxMemory is the most memory in GiB a VM may ask for on a host with
// hostBytes, by FitMemory's rule: the host's whole GiB less 2, or half of
// them on a host of 4 GiB or less, where that's more.
func MaxMemory(hostBytes uint64) float64 {
	h := float64(hostBytes / gib)
	return max(h-2, h/2)
}
