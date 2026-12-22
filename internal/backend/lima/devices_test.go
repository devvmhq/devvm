package lima

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/devvmhq/devvm/internal/agents"
	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/msg"
)

// What each bus leaves a VM's disks and shared folders, as the budget
// e2e section boots it: this many start, and one more doesn't.
func TestBusRooms(t *testing.T) {
	want := map[string]int{"qemu amd64": 24, "qemu arm64": 24, "vz arm64": 20}
	got := map[string]int{}
	for _, b := range buses() {
		got[b.driver+" "+b.arch] = b.room()
	}
	for k, n := range want {
		if got[k] != n {
			t.Errorf("%s leaves %d, want %d", k, got[k], n)
		}
	}
	if len(got) != len(want) {
		t.Errorf("rooms %v, want %v", got, want)
	}
}

// devvm's own VMs fit each bus: one with every agent, a base with layers
// and a disk set aside, and one that carries an old disk over, with six
// disks and one shared folder. An agent too many for a bus fails here.
func TestOwnVMsFitEachBus(t *testing.T) {
	every := backend.Want{Project: "/p"}
	for _, name := range agents.Names() {
		every.AgentDirs = append(every.AgentDirs, "/store/agents/"+name+"/dirs")
	}
	ordinary := devicesVM(4, mount{Location: "/tools", MountPoint: ptr("/mnt/devvm-tools"), Writable: ptr(false)})
	if n, want := devices(ordinary, &every), 4+2+len(agents.Names()); n != want {
		t.Errorf("a VM with every agent has %d devices, want %d", n, want)
	}
	carry := devicesVM(6, mount{Location: "/rescue", MountPoint: ptr("/mnt/devvm-rescue"), Writable: ptr(false)})
	if n := devices(carry, nil); n != 7 {
		t.Errorf("a VM that carries an old disk over has %d devices, want 7", n)
	}
	for _, b := range buses() {
		if n := devices(ordinary, &every); n > b.room() {
			t.Errorf("%s on %s has room for %d devices, and a VM with every agent has %d", b.name, b.arch, b.room(), n)
		}
		if n := devices(carry, nil); n > b.room() {
			t.Errorf("%s on %s has room for %d devices, and a VM that carries an old disk over has %d", b.name, b.arch, b.room(), n)
		}
	}
}

// devicesVM is a VM with that many additional disks, and ms.
func devicesVM(disks int, ms ...mount) instance {
	in := instance{Name: "v", Config: &config{Mounts: ms}}
	for i := range disks {
		in.Config.AdditionalDisks = append(in.Config.AdditionalDisks, limaDisk{Name: fmt.Sprintf("d%d", i)})
	}
	return in
}

// A start with one disk or shared folder more than its bus has room for is
// refused before anything of Lima's runs, whichever kind the last one is,
// and one that fills the bus starts. What counts is what the VM starts
// with: the start's own folders, and not the ones it takes out.
func TestStartCountsDevices(t *testing.T) {
	for _, tc := range []struct {
		name, goos, arch string
		mountType        string
		disks, mounts    int
		writable         int           // writable folders at their own paths, /w0 on
		old              bool          // a folder of an agent's that the start doesn't want
		want             *backend.Want // nil starts it as its config is
		refused          string
	}{
		{name: "vz, full", goos: "darwin", arch: "arm64", disks: 2, mounts: 18},
		{
			name: "vz, a folder over", goos: "darwin", arch: "arm64", disks: 2, mounts: 19,
			refused: "have=21 room=20",
		},
		{name: "vz, a disk over", goos: "darwin", arch: "arm64", disks: 21, refused: "have=21 room=20"},
		{name: "QEMU on x86_64, full", goos: "linux", arch: "amd64", disks: 4, mounts: 20},
		{name: "QEMU on x86_64, over", goos: "linux", arch: "amd64", disks: 4, mounts: 21, refused: "have=25 room=24"},
		{name: "QEMU on arm64, full", goos: "linux", arch: "arm64", mounts: 24},
		{name: "QEMU on arm64, over", goos: "linux", arch: "arm64", mounts: 25, refused: "have=25 room=24"},
		{
			name: "over with the start's own agent folder", goos: "linux", arch: "amd64", mounts: 24,
			want: &backend.Want{AgentDirs: []string{"/new"}}, refused: "have=25 room=24",
		},
		{
			name: "full with the start's own project folder", goos: "linux", arch: "amd64", mounts: 23,
			want: &backend.Want{Project: "/new"},
		},
		{
			name: "full once the start takes out an agent's old folder", goos: "linux", arch: "amd64", mounts: 24, old: true,
			want: &backend.Want{},
		},
		{
			// Nothing of the start's differs, so no edit takes any out.
			name: "over with writable folders of the user's at their own paths", goos: "linux", arch: "amd64", mounts: 4, writable: 21,
			want: &backend.Want{Project: "/w0"}, refused: "have=25 room=24",
		},
		// ssh serves these, so they take no device.
		{name: "folders over ssh", goos: "linux", arch: "amd64", mountType: "reverse-sshfs", mounts: 40},
		// Nobody has measured an Intel Mac, so devvm leaves it to vz.
		{name: "vz on an Intel Mac", goos: "darwin", arch: "amd64", mounts: 40},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l, f, _ := testLima(t, tc.goos)
			l.Arch = tc.arch
			var ms []mount
			for i := range tc.mounts {
				// With a place of their own in the VM, as the user's folders,
				// which a start keeps.
				ms = append(ms, mount{Location: fmt.Sprintf("/m%d", i), MountPoint: ptr(fmt.Sprintf("/mnt/m%d", i)), Writable: ptr(false)})
			}
			for i := range tc.writable {
				ms = append(ms, mount{Location: fmt.Sprintf("/w%d", i), Writable: ptr(true)})
			}
			if tc.old {
				ms = append(ms, readOnly([]string{"/old"})...)
			}
			in := devicesVM(tc.disks, ms...)
			raw, err := json.Marshal(map[string]any{
				"name": "v", "status": "Stopped", "vmType": map[string]string{"darwin": "vz", "linux": "qemu"}[tc.goos],
				"config": map[string]any{"mounts": ms, "mountType": tc.mountType, "additionalDisks": in.Config.AdditionalDisks},
			})
			if err != nil {
				t.Fatal(err)
			}
			f.out["limactl list --json"] = string(raw)
			err = l.start(t.Context(), "v", tc.want, backend.Confinement{SSHPort: 2222})
			ran := slices.ContainsFunc(f.lines(), func(s string) bool { return strings.Contains(s, " start ") })
			if tc.refused == "" {
				if err != nil || !ran {
					t.Errorf("start: %v, ran %q", err, f.lines())
				}
				return
			}
			if msg.IDOf(err) != "vm_devices_over" || !strings.Contains(msg.NamesOf(err), tc.refused) {
				t.Errorf("start: %v, want vm_devices_over with %s", msg.NamesOf(err), tc.refused)
			}
			if got := f.lines(); len(got) > 0 {
				t.Errorf("ran %q before it refused", got)
			}
		})
	}
}
