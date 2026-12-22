//go:build e2e

package e2e

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
)

// bus is what a driver's PCI bus holds, as it was measured: how many disks
// and shared folders beside Lima's own devices, how many functions the
// guest then lists on it, the device numbers left empty, and what the
// driver says of one device more.
type bus struct {
	room, functions int
	empty           []int
	over            string
}

// hostBus is this host's.
func hostBus() (bus, error) {
	const qemuOver = "PCI: no slot/function available for"
	switch runtime.GOOS + "/" + runtime.GOARCH {
	case "darwin/arm64":
		return bus{room: 20, functions: 29, empty: []int{2, 3, 4}, over: "VZErrorDomain Code=1 "}, nil
	case "linux/amd64":
		return bus{room: 24, functions: 34, over: qemuOver}, nil
	case "linux/arm64":
		return bus{room: 24, functions: 32, over: qemuOver}, nil
	}
	return bus{}, errors.New("nobody has measured " + runtime.GOOS + "/" + runtime.GOARCH)
}

// budgetSection: devvm's table of how many disks and shared folders a
// VM's bus holds (internal/backend/lima's buses) is this host's real one.
// A VM given shared folders until it's one over is refused before Lima
// runs, its config as it was. With that folder taken out, as the refusal
// says, it boots with its bus full and the guest has every device. One
// disk more, started with Lima itself, is one the driver refuses.
func budgetSection(s *S) {
	s.Section("budget")
	b, err := hostBus()
	if err != nil {
		s.Skip("budget: the VM's bus", err.Error())
		return
	}
	bg := &budget{s: s, bus: b, disk: "e2e-budget"}
	bg.dir, err = s.NewProject("budget")
	s.Check("budget: a VM one shared folder over what its bus holds is refused, and its Lima config stays as it was", func() error {
		if err != nil {
			return err
		}
		return bg.refused()
	}, Builds())
	s.Check(fmt.Sprintf("budget: with that folder taken out, the VM boots with all %d of its disks and shared folders", b.room), bg.full)
	s.Check("budget: the driver refuses the VM with one disk more", bg.driverRefuses)
	s.Note("budget: measured on " + bg.version())
	if bg.dir != "" {
		_, _ = s.Devvm(bg.dir, "rm", "--force", "--no-export")
	}
	_, _ = s.Limactl("disk", "delete", "--tty=false", "--force", bg.disk)
}

// budget is the budget section's VM.
type budget struct {
	s       *S
	bus     bus
	dir, vm string
	added   int    // the shared folders given to it
	disk    string // the Lima disk given to it
}

// refused makes the VM, fills its bus with shared folders and one more, and
// checks that devvm refuses to start it.
func (b *budget) refused() error {
	vm, res, err := b.s.launch(Cmd{Args: []string{b.s.sb.devvm, "--network", "open", "--agents", "none"}, Dir: b.dir, Stdin: "exit\n"})
	if err != nil {
		return fmt.Errorf("%w\n%s", err, lastLines(res.Out, 20))
	}
	b.vm = vm
	if _, err := b.s.Devvm(b.dir, "stop"); err != nil {
		return err
	}
	own, err := b.devices()
	if err != nil {
		return err
	}
	b.s.Note(fmt.Sprintf("budget: a VM of base has %d disks and shared folders of devvm's, of %d", own, b.bus.room))
	b.added = b.bus.room - own + 1
	var ms []map[string]any
	for i := range b.added {
		dir := filepath.Join(b.s.sb.work, "budget", fmt.Sprintf("m%d", i))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, "mark"), fmt.Appendf(nil, "mark %d\n", i), 0o600); err != nil {
			return err
		}
		ms = append(ms, map[string]any{"location": dir, "mountPoint": fmt.Sprintf("/mnt/budget/m%d", i), "writable": false})
	}
	set, err := json.Marshal(ms)
	if err != nil {
		return err
	}
	if _, err := b.s.Limactl("edit", "--tty=false", vm, "--set", ".mounts += "+string(set)); err != nil {
		return err
	}
	return b.devvmRefuses()
}

// devvmRefuses checks that devvm refuses to start the VM, one device over,
// and leaves its config alone.
func (b *budget) devvmRefuses() error {
	file := filepath.Join(b.s.sb.lima, b.vm, "lima.yaml")
	before := readText(file)
	res, err := DevvmIn(b.s, b.dir, "exit\n", []string{"DEVVM_MESSAGES=names"})
	want := fmt.Sprintf("have=%d room=%d vm=%s", b.bus.room+1, b.bus.room, b.vm)
	switch {
	case err == nil:
		return errors.New("devvm started it")
	case !strings.Contains(res.Out, "vm_devices_over ") || !strings.Contains(res.Out, want):
		return fmt.Errorf("devvm said %q, not vm_devices_over with %s", lastLines(res.Out, 5), want)
	case before == "" || readText(file) != before:
		return errors.New("its lima.yaml changed")
	case b.s.Status(b.vm) != "Stopped":
		return errors.New("it's " + b.s.Status(b.vm))
	}
	return nil
}

// full takes the last folder out and starts the VM, which has every
// disk and folder.
func (b *budget) full() error {
	if b.added == 0 {
		return errNo
	}
	if _, err := b.s.Limactl("edit", "--tty=false", b.vm, "--set", ".mounts |= .[:-1]"); err != nil {
		return err
	}
	b.added--
	if err := b.atRoom(); err != nil {
		return err
	}
	if res, err := DevvmIn(b.s, b.dir, "exit\n", nil); err != nil {
		return fmt.Errorf("%w\n%s", err, lastLines(res.Out, 20))
	}
	r, err := b.s.InVM(b.vm, `ls /sys/bus/pci/devices; cat /mnt/budget/m*/mark`)
	if err != nil {
		return fmt.Errorf("%w: %s", err, r.Out)
	}
	for i := range b.added {
		if !HasLine(r.Stdout, fmt.Sprintf("mark %d", i)) {
			return fmt.Errorf("the VM doesn't have shared folder %d of %d", i, b.added)
		}
	}
	return b.busFull(r.Stdout)
}

// busFull checks the devices the guest listed: as many functions as were
// measured, on every device number but the empty ones.
func (b *budget) busFull(list string) error {
	functions, used := 0, map[int]bool{}
	for _, line := range strings.Split(list, "\n") {
		var slot, function int
		if n, _ := fmt.Sscanf(line, "0000:00:%x.%d", &slot, &function); n == 2 {
			functions++
			used[slot] = true
		}
	}
	if functions != b.bus.functions {
		return fmt.Errorf("its bus has %d functions, not %d:\n%s", functions, b.bus.functions, list)
	}
	for slot := range 32 {
		if used[slot] == slices.Contains(b.bus.empty, slot) {
			return fmt.Errorf("device number %d: used %v:\n%s", slot, used[slot], list)
		}
	}
	return nil
}

// driverRefuses gives the full VM a disk more, which devvm refuses, and
// starts it with Lima itself: its driver refuses it too, for that reason.
func (b *budget) driverRefuses() error {
	if b.vm == "" {
		return errNo
	}
	if _, err := b.s.Devvm(b.dir, "stop"); err != nil {
		return err
	}
	if err := b.atRoom(); err != nil {
		return err
	}
	_, _ = b.s.Limactl("disk", "delete", "--tty=false", "--force", b.disk)
	if _, err := b.s.Limactl("disk", "create", "--tty=false", "--size", "16MiB", b.disk); err != nil {
		return err
	}
	if _, err := b.s.Limactl("edit", "--tty=false", b.vm, "--set", `.additionalDisks += [{"name": "`+b.disk+`", "format": false, "mount": false}]`); err != nil {
		return err
	}
	if err := b.devvmRefuses(); err != nil {
		return err
	}
	res, err := b.s.Limactl("start", "--tty=false", b.vm)
	if err == nil {
		return errors.New("Lima started it")
	}
	// The hostagent logs its driver's error as it exits, which can be after
	// limactl start has.
	return b.s.Until(30*time.Second, func() error {
		if log := readText(filepath.Join(b.s.sb.lima, b.vm, "ha.stderr.log")); !strings.Contains(log, b.bus.over) {
			return fmt.Errorf("its driver's log doesn't say %q:\n%s\n%s", b.bus.over, lastLines(log, 5), lastLines(res.Out, 5))
		}
		return nil
	})
}

// devices is how many disks and shared folders the VM's config has, as
// Lima lists it.
func (b *budget) devices() (int, error) {
	r, err := b.s.Limactl("list", "--json", b.vm)
	if err != nil {
		return 0, err
	}
	var in struct {
		Config struct {
			Mounts          []json.RawMessage `json:"mounts"`
			AdditionalDisks []json.RawMessage `json:"additionalDisks"`
		} `json:"config"`
	}
	if err := json.Unmarshal([]byte(r.Stdout), &in); err != nil {
		return 0, err
	}
	return len(in.Config.Mounts) + len(in.Config.AdditionalDisks), nil
}

// atRoom checks that the VM's config fills its bus.
func (b *budget) atRoom() error {
	n, err := b.devices()
	if err == nil && n != b.bus.room {
		err = fmt.Errorf("it has %d disks and shared folders, not %d", n, b.bus.room)
	}
	return err
}

// version is this host's driver, as it names itself: a new one can bring
// another bus.
func (b *budget) version() string {
	args := []string{"sw_vers", "-productVersion"}
	if runtime.GOOS == "linux" {
		args = []string{map[string]string{"amd64": "qemu-system-x86_64", "arm64": "qemu-system-aarch64"}[runtime.GOARCH], "--version"}
	}
	r, err := b.s.Run(Cmd{Args: args})
	if err != nil {
		return "a host whose driver gives no version: " + err.Error()
	}
	first, _, _ := strings.Cut(r.Stdout, "\n")
	return runtime.GOOS + "/" + runtime.GOARCH + ", " + first
}
