package lima

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/vmname"
)

func toolsSpec(t *testing.T, out string) backend.ToolsSpec {
	t.Helper()
	return backend.ToolsSpec{
		Base: baseKey, Out: out, OutAt: "/mnt/devvm-tools", Net: backend.NetInternet,
		Script: backend.Script{Name: "build.sh", Data: []byte("#!/bin/bash\n")},
		Args:   []string{"node", "24.21.0", "node-24.21.0-0123456789ab.erofs"},
	}
}

// The tools build: base stopped first, a leftover build VM deleted, then a
// clone of base whose only mount is the build's own folder, writable and
// uncached, started confined, the script run with its arguments, and the VM deleted.
func TestBuildTools(t *testing.T) {
	l, f := buildLima(t, "linux", "Running")
	f.out["limactl list --json"] += `{"name":"` + string(ToolsVM) + `","status":"Stopped"}` + "\n"
	out := t.TempDir()
	if err := l.BuildTools(t.Context(), toolsSpec(t, out)); err != nil {
		t.Fatal(err)
	}
	checkLines(t, f.lines(), []string{
		"limactl stop devvm-img-" + baseKey,
		"limactl delete -f " + string(ToolsVM),
		`limactl clone --tty=false --mount-none --set .mounts = [{"location":"` + out +
			`","mountPoint":"/mnt/devvm-tools","writable":true,"9p":{"cache":"none"}}] devvm-img-` + baseKey + " " + string(ToolsVM),
		"limactl edit --tty=false " + string(ToolsVM) + " --set .ssh.localPort=",
		"limactl start --tty=false " + string(ToolsVM),
		"limactl shell --start=false --workdir / " + string(ToolsVM) + " bash -s -- node 24.21.0 node-24.21.0-0123456789ab.erofs",
		"limactl delete -f " + string(ToolsVM),
	})
}

// A build side by side with others uses its slot's own VM, of the size
// it's given, and deletes only that one's leftover.
func TestBuildToolsSlot(t *testing.T) {
	l, f := buildLima(t, "darwin", "Stopped")
	f.out["limactl list --json"] += `{"name":"` + string(ToolsVM) + `","status":"Running"}` + "\n" +
		`{"name":"devvm-tools-build-3","status":"Stopped"}` + "\n"
	out := t.TempDir()
	spec := toolsSpec(t, out)
	spec.Slot, spec.Slots, spec.Size = 2, 4, backend.Size{CPUs: 2, MemoryGiB: 2}
	if err := l.BuildTools(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	checkLines(t, f.lines(), []string{
		"limactl delete -f devvm-tools-build-3",
		`limactl clone --tty=false --mount-none --set .mounts = [{"location":"` + out +
			`","mountPoint":"/mnt/devvm-tools","writable":true,"9p":{"cache":"none"}}] --cpus=2 --memory=2 devvm-img-` + baseKey + " devvm-tools-build-3",
		"limactl edit --tty=false devvm-tools-build-3 --set .ssh.localPort=",
		"limactl network list",
		"sandbox-exec ",
		"limactl shell --start=false --workdir / devvm-tools-build-3 bash -s -- node 24.21.0 node-24.21.0-0123456789ab.erofs",
		"limactl delete -f devvm-tools-build-3",
	})
	for _, line := range f.lines() {
		if strings.Contains(line, " "+string(ToolsVM)+" ") || strings.HasSuffix(line, " "+string(ToolsVM)) {
			t.Errorf("touched the first slot's VM: %s", line)
		}
	}
}

// The first slot's build deletes the build VMs a killed run left in the
// slots this run doesn't use, however few it uses, and never one of the
// slots it does use, whose builds run beside it.
func TestBuildToolsLeftovers(t *testing.T) {
	l, f := buildLima(t, "darwin", "Stopped")
	f.out["limactl list --json"] += `{"name":"` + string(ToolsVM2) + `","status":"Running"}` + "\n" +
		`{"name":"` + string(ToolsVM3) + `","status":"Running"}` + "\n" +
		`{"name":"` + string(ToolsVM4) + `","status":"Stopped"}` + "\n"
	spec := toolsSpec(t, t.TempDir())
	spec.Slots = 2
	if err := l.BuildTools(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	lines := f.lines()
	for vm, want := range map[vmname.VM]bool{ToolsVM2: false, ToolsVM3: true, ToolsVM4: true} {
		if got := slices.Contains(lines, "limactl delete -f "+string(vm)); got != want {
			t.Errorf("deleted %s: %v, want %v", vm, got, want)
		}
	}
	// A later slot's build deletes only its own.
	l, f = buildLima(t, "darwin", "Stopped")
	f.out["limactl list --json"] += `{"name":"` + string(ToolsVM4) + `","status":"Stopped"}` + "\n"
	spec.Slot = 1
	if err := l.BuildTools(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(f.lines(), "limactl delete -f "+string(ToolsVM4)) {
		t.Error("the second slot's build deleted the fourth's VM")
	}
	if vms := toolsVMs(); len(vms) != backend.MaxToolSlots || slices.Contains(vms[:], "") {
		t.Errorf("the slots' build VMs: %q, want one for each of %d", toolsVMs(), backend.MaxToolSlots)
	}
}

// DeleteToolsLeft deletes every slot's build VM that's there, running or
// stopped, and no other VM, and returns those it deleted.
func TestDeleteToolsLeft(t *testing.T) {
	l, f := buildLima(t, "darwin", "Stopped")
	f.out["limactl list --json"] += `{"name":"` + string(ToolsVM) + `","status":"Running"}` + "\n" +
		`{"name":"` + string(ToolsVM3) + `","status":"Stopped"}` + "\n" +
		`{"name":"devvm-tools-build-5","status":"Stopped"}` + "\n" +
		`{"name":"devvm-web-12345612345602","status":"Stopped"}` + "\n"
	got, err := l.DeleteToolsLeft(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if want := []vmname.VM{ToolsVM, ToolsVM3}; !slices.Equal(got, want) {
		t.Errorf("returned %q, want %q", got, want)
	}
	var deleted []string
	for _, line := range f.lines() {
		if vm, ok := strings.CutPrefix(line, "limactl delete -f "); ok {
			deleted = append(deleted, vm)
		}
	}
	if want := []string{string(ToolsVM), string(ToolsVM3)}; !slices.Equal(deleted, want) {
		t.Errorf("deleted %q, want %q", deleted, want)
	}
}

// With CAs, their script runs first and the build script starts with
// their variables, as an image build's steps do.
func TestBuildToolsTrust(t *testing.T) {
	l, f := buildLima(t, "linux", "Stopped")
	spec := toolsSpec(t, t.TempDir())
	spec.Trust = backend.Trust{Add: backend.Script{Name: "ca.sh", Data: []byte("add\n")}, Env: []byte("export CA=1\n")}
	if err := l.BuildTools(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	var inputs []string
	for _, c := range f.calls {
		if slices.Contains(c.argv, "-s") {
			inputs = append(inputs, c.stdin)
		}
	}
	if want := []string{"add\n", "export CA=1\n#!/bin/bash\n"}; !slices.Equal(inputs, want) {
		t.Errorf("inputs %q, want %q", inputs, want)
	}
}

// A failed script is a logged tools_build_failed; the VM is left to the
// run's cleanup, so the run log ends with the script's output.
func TestBuildToolsFails(t *testing.T) {
	l, f := buildLima(t, "darwin", "Stopped")
	f.fail = []string{"limactl shell --start=false --workdir / " + string(ToolsVM) + " bash -s"}
	err := l.BuildTools(t.Context(), toolsSpec(t, t.TempDir()))
	if e, ok := errors.AsType[*backend.LoggedError](err); !ok || e.Msg.ID() != "tools_build_failed" {
		t.Fatalf("BuildTools = %v", err)
	}
	lines := f.lines()
	if last := lines[len(lines)-1]; !strings.HasPrefix(last, "limactl shell --start=false --workdir / "+string(ToolsVM)) {
		t.Errorf("last call %q, want the script", last)
	}
}

// The run's cleanup deletes a failed build's VM only once it holds the
// share's lock again (Hold), and holds it while it deletes; while another
// devvm has the share, it leaves the VM to that devvm's build.
func TestBuildToolsCleanupHolds(t *testing.T) {
	for _, free := range []bool{true, false} {
		l, f := buildLima(t, "darwin", "Stopped")
		var cleanups []func(context.Context)
		l.Reporter = &msg.Fake{OnCleanup: func(c func(context.Context)) func() {
			cleanups = append(cleanups, c)
			return func() {}
		}}
		f.fail = []string{"limactl shell --start=false --workdir / " + string(ToolsVM) + " bash -s"}
		f.out["limactl list --json "+string(ToolsVM)] = `{"name":"` + string(ToolsVM) + `","status":"Stopped"}`
		spec := toolsSpec(t, t.TempDir())
		held, released := false, false
		spec.Hold = func() (func(), bool) {
			held = free
			return func() { released = true }, free
		}
		if err := l.BuildTools(t.Context(), spec); err == nil {
			t.Fatal("BuildTools: no error")
		}
		before := len(f.lines())
		for _, c := range cleanups {
			c(t.Context())
		}
		deleted := slices.Contains(f.lines()[before:], "limactl delete -f "+string(ToolsVM))
		if deleted != free || held != free || released != free {
			t.Errorf("the share free %v: deleted %v, held %v, released %v", free, deleted, held, released)
		}
	}
}

func TestBuildToolsRefuses(t *testing.T) {
	for name, change := range map[string]func(*backend.ToolsSpec){
		"a missing base":     func(s *backend.ToolsSpec) { s.Base = layerKey },
		"a comma in its out": func(s *backend.ToolsSpec) { s.Out = "/tmp/a,b" },
	} {
		t.Run(name, func(t *testing.T) {
			l, f := buildLima(t, "darwin", "Stopped")
			spec := toolsSpec(t, t.TempDir())
			change(&spec)
			if err := l.BuildTools(t.Context(), spec); err == nil {
				t.Error("BuildTools succeeded")
			}
			for _, line := range f.lines() {
				if strings.Contains(line, "clone") || strings.Contains(line, "start") {
					t.Errorf("made a VM: %s", line)
				}
			}
		})
	}
}
