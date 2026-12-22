package lima

import (
	"path/filepath"
	"strconv"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/msg"
)

// bus is what one of Lima's drivers gives a VM's devices on one
// architecture: a single PCI bus, where every disk and every shared folder
// is a device with a number of its own, beside Lima's own devices. Lima
// checks nothing before it starts a VM with more than fit, and neither
// QEMU's error nor vz's names the reason to a user, so devvm counts first
// (checkDevices).
type bus struct {
	driver string // Lima's name for it (instance.VMType)
	arch   string // Go's name for it
	name   string // the driver's, as messages have it
	// numbers is how many device numbers the bus has free for Lima's own
	// devices, a VM's disks and its shared folders.
	numbers int
	// own are Lima's own devices among them.
	own []string
}

// room is how many disks and shared folders the bus has numbers for,
// beside its boot disk's and cidata's, which are Lima's own.
func (b bus) room() int { return b.numbers - len(b.own) }

// buses are the buses devvm knows, each room measured by starting VMs
// with that many devices and one more, as the budget e2e section does: vz's
// on macOS 27.2.1, and QEMU's on 8.2.2 and 10.2.1 (arm64) and on 10.1.5
// (amd64). An Intel Mac's vz has none, as nobody has measured it, so
// nothing is refused there. A new Lima can bring devices of its own:
// maintaining.md's "Updating pinned versions" says what to check.
func buses() []bus {
	common := []string{"USB controller", "boot disk", "SCSI controller of cidata's CD-ROM", "network", "random numbers", "console"}
	return []bus{
		// q35's number 0 is the host bridge, and 31 the ICH9 chip's.
		{driver: "qemu", arch: "amd64", name: "QEMU", numbers: 30, own: common},
		// virt's number 0 is the host bridge.
		{driver: "qemu", arch: "arm64", name: "QEMU", numbers: 31, own: append([]string{"serial port"}, common...)},
		// vz's number 0 is the host bridge, and it keeps 1 to 4 for network
		// devices, Lima's among them.
		{
			driver: "vz", arch: "arm64", name: "Apple's Virtualization framework", numbers: 27,
			own: []string{"console", "boot disk", "cidata", "random numbers", "memory balloon", "socket", "USB controller"},
		},
	}
}

// driverOn is the instance's driver on a host of goos: vz or qemu, Lima's
// default there when it names none.
func (in instance) driverOn(goos string) string {
	switch {
	case in.VMType != "":
		return in.VMType
	case goos == "darwin":
		return "vz"
	}
	return "qemu"
}

// devices is how many disks and shared folders of in's a start as w wants
// it (nil for one that leaves its config's as they are) attaches, each a
// device on its bus. Folders shared over ssh (reverse-sshfs) take none.
func devices(in instance, w *backend.Want) int {
	n := len(in.Config.AdditionalDisks)
	if in.Config.MountType == "reverse-sshfs" {
		return n
	}
	ms := in.Config.Mounts
	if w != nil {
		ms, _ = wantMounts(in, *w)
	}
	return n + len(ms)
}

// checkDevices refuses a start of in, as w wants it, with more disks and
// shared folders than its driver's bus has room for. devvm's own always
// fit, so whatever is over is the user's.
func checkDevices(l *Lima, in instance, w *backend.Want) error {
	driver, n := in.driverOn(l.OS), devices(in, w)
	for _, b := range buses() {
		if b.driver == driver && b.arch == l.Arch && n > b.room() {
			return msg.VMDevicesOver(b.name, filepath.Join(l.Dirs.LimaVM(in.Name), "lima.yaml"), strconv.Itoa(n), strconv.Itoa(b.room()), in.Name)
		}
	}
	return nil
}
