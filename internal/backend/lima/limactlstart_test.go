package lima

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/platform"
)

// Only a start, limactl start's or another command's --start, is one
// devvm limactl runs itself on macOS, as devvm's own start of an open VM
// runs, and each is planned as limactl reads its arguments: options
// anywhere until "--", but a shell's only until its VM; limactl start's
// own only when they leave the VM as it is; and only a VM in devvm's Lima
// home, but for the one a clone or a rename makes.
func TestPlanStart(t *testing.T) {
	d := sandboxDirs(t)
	writeAt(t, filepath.Join(mkdir(t, d.LimaVM(pidVM)), "lima.yaml"), "{}\n")
	vm := pidVM.String()
	const noVM, option = "limactl_start_no_vm", "limactl_start_option_refused"
	for _, c := range []struct {
		args                 string
		start, before, after string // "" for none
		input                bool
		refused              string
	}{
		{args: "start " + vm, start: "start " + vm, input: true},
		{args: "--log-level debug start --timeout 5m " + vm + " --progress", start: "--log-level debug start --timeout 5m --progress " + vm, input: true},
		{args: "start -y " + vm, start: "start -y " + vm, input: true},
		{args: "start --cpus 2 " + vm, refused: option},
		{args: "start --foreground " + vm, refused: option},
		{args: "start --set .cpus=2 " + vm, refused: option},
		{args: "start", refused: noVM},
		{args: "start template:docker", refused: noVM},
		{args: "start ./vm.yaml", refused: noVM},
		{args: "start devvm-q-0123456789abcd", refused: noVM},
		{args: "shell --start " + vm, start: "start --tty=false " + vm, after: "shell --start=false " + vm},
		{args: "--debug shell --start --workdir / " + vm + " bash -c x", start: "--debug start --tty=false " + vm, after: "--debug shell --start=false --workdir / " + vm + " bash -c x"},
		{args: "--start shell " + vm}, // signalsPIDs refuses an option before the command that isn't the root's
		{args: "start --help " + vm},
		{args: "start --help=false " + vm, start: "start --help=false " + vm, input: true},
		// The last --help counts, as pflag has it.
		{args: "start --help --help=false " + vm, start: "start --help --help=false " + vm, input: true},
		{args: "start -h --help=false " + vm, start: "start -h --help=false " + vm, input: true},
		{args: "start --help=false -h " + vm},
		{args: "edit --start -h --help=false " + vm, start: "start --tty=false " + vm, before: "edit --start=false -h --help=false " + vm},
		{args: "start --help=maybe " + vm, refused: option},
		{args: "start --image-variant -h " + vm, refused: option},
		{args: "edit --start --image-variant -h " + vm, refused: option},
		{args: "shell --start " + vm + " man --help", start: "start --tty=false " + vm, after: "shell --start=false " + vm + " man --help"},
		{args: "shell --start " + vm + " grep --start x", start: "start --tty=false " + vm, after: "shell --start=false " + vm + " grep --start x"},
		{args: "shell " + vm + " grep --start x"},
		{args: "shell --start=false " + vm},
		{args: "shell --start --start=0 " + vm},
		{args: "shell --start --help " + vm},
		{args: "shell --start --bogus " + vm, refused: option},
		{args: "shell --start -x " + vm, refused: option},
		{args: "shell --start", refused: noVM},
		{args: "edit --start " + vm + " --set .cpus=2", start: "start --tty=false " + vm, before: "edit --start=false " + vm + " --set .cpus=2"},
		{args: "edit --set --start " + vm},
		{args: "edit --start=maybe " + vm}, // limactl refuses it, running nothing
		{args: "edit --start --start=maybe " + vm, refused: option},
		{args: "edit --start ./vm.yaml", refused: noVM},
		{args: "clone --start " + vm + " devvm-n-0123456789abcd", start: "start --tty=false devvm-n-0123456789abcd", before: "clone --start=false " + vm + " devvm-n-0123456789abcd"},
		{args: "rename " + vm + " devvm-n-0123456789abcd --start=true", start: "start --tty=false devvm-n-0123456789abcd", before: "rename --start=false " + vm + " devvm-n-0123456789abcd"},
		{args: "clone --start " + vm, refused: noVM},
		{args: "clone --start -- " + vm + " devvm-n-0123456789abcd", start: "start --tty=false devvm-n-0123456789abcd", before: "clone --start=false -- " + vm + " devvm-n-0123456789abcd"},
		{args: "list"},
		{args: "delete " + vm},
	} {
		p, ok, err := planStart(d, strings.Fields(c.args))
		if c.refused != "" {
			if m, isMsg := errors.AsType[msg.M](err); !isMsg || m.ID() != c.refused || ok {
				t.Errorf("%s: %v %v, want %s", c.args, ok, err, c.refused)
			}
			continue
		}
		if err != nil || ok != (c.start != "") {
			t.Errorf("%s: %v %v, want a plan %v", c.args, ok, err, c.start != "")
			continue
		}
		if !ok {
			continue
		}
		got := [3]string{strings.Join(p.start, " "), strings.Join(p.before, " "), strings.Join(p.after, " ")}
		if want := [3]string{c.start, c.before, c.after}; got != want || p.input != c.input {
			t.Errorf("%s: start, before, after %q (input %v), want %q (%v)", c.args, got, p.input, want, c.input)
		}
		// devvm's watch knows its limactl start by the VM, last
		// (vmPIDs.spawned).
		if p.start[len(p.start)-1] != p.vm.String() || !slices.Contains(p.start, "start") {
			t.Errorf("%s: the start %q doesn't end with its VM %s", c.args, p.start, p.vm)
		}
	}
}

// devvm limactl start of a stopped slim VM on macOS leaves its disks as
// they are, no delete or import, but zeroes the header root in the VM
// wrote into their first bytes, so Lima's start converts nothing, and
// starts it under the signals' profile. A command that signals what the
// pid files name, or a start that would change the VM, runs nothing.
func TestLimactlStartSlim(t *testing.T) {
	l, stubs := slimStub(t, "darwin")
	ctx := t.Context()
	if err := l.CreateVM(ctx, slimKey, slimVMSpec(slimVMName)); err != nil {
		t.Fatal(err)
	}
	names := diskSetRE.FindStringSubmatch(cloneOf(t, stubCalls(t, stubs), slimVMName))[1:]
	if err := l.Start(ctx, slimVMName, backend.Want{}, backend.Confinement{}); err != nil {
		t.Fatal(err)
	}
	if err := l.Stop(ctx, slimVMName); err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		if err := os.WriteFile(slimDisks{l}.file(n), qcow2Head(), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, refused := range [][]string{{"stop", slimVMName.String()}, {"start", "--cpus", "2", slimVMName.String()}} {
		stubs.Reset(t)
		if err := Limactl(ctx, l, refused); err == nil {
			t.Errorf("%q: ran", refused)
		}
		if got := stubCalls(t, stubs); len(got) != 0 {
			t.Errorf("%q ran %q", refused, got)
		}
	}
	stubs.Reset(t)
	if err := Limactl(ctx, l, []string{"start", "--tty=false", slimVMName.String()}); err != nil {
		t.Fatal(err)
	}
	got := stubCalls(t, stubs)
	if slices.ContainsFunc(got, func(c string) bool { return strings.HasPrefix(c, "limactl disk") }) || !slices.Contains(got, "limactl start --tty=false "+slimVMName.String()) {
		t.Errorf("calls %q, want the start alone, its disks kept", got)
	}
	for _, n := range names {
		b, err := os.ReadFile(slimDisks{l}.file(n))
		if err != nil || bytes.Contains(b, qcow2Head()) || len(b) != len(qcow2Head()) {
			t.Errorf("%s: %v, its header still there %v, made again %v", n, err, bytes.Contains(b, qcow2Head()), len(b) != len(qcow2Head()))
		}
	}
	if err := (&ExitedError{Code: 3}).Error(); err != "limactl exited with 3" {
		t.Errorf("ExitedError: %q", err)
	}
}

// mkdir makes dir, and returns it.
func mkdir(t *testing.T, dir string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

// devvm limactl's start of a stopped VM on macOS runs the command it
// comes with first, then limactl start under the profile that keeps it
// from signalling any process but its own, with the VM's pid lock held
// and its pid files taken off first, and records the hostagent that
// limactl start starts, by its pid and start, as devvm's own start does,
// so a later stop pins it. Its exit code is limactl's, and a VM that runs
// isn't started.
func TestPassStart(t *testing.T) {
	const starter, agent = 101, 102
	for _, c := range []struct {
		name, status string
		exit         int
		want         []string
	}{
		{"stopped", "Stopped", 0, []string{"limactl edit --start=false " + pidVM.String(), "limactl start --tty=false " + pidVM.String()}},
		{"its start fails", "Stopped", 3, []string{"limactl edit --start=false " + pidVM.String(), "limactl start --tty=false " + pidVM.String()}},
		{"running", "Running", 0, []string{"limactl edit --start=false " + pidVM.String()}},
	} {
		t.Run(c.name, func(t *testing.T) {
			l, f, _ := pidLima(t, "darwin")
			// devvm limactl's edit, as limactl's own, takes no instance
			// lock, as it never did.
			f.t = nil
			f.out["limactl list --json"] = `{"name":"` + pidVM.String() + `","status":"` + c.status + `","config":{}}`
			dir := l.Dirs.LimaVM(pidVM)
			writeAt(t, filepath.Join(dir, "lima.yaml"), "{}\n")
			writeAt(t, filepath.Join(dir, "vz.pid"), "1\n") // a decoy's, which the start takes off
			mkdir(t, l.Dirs.VM(pidVM).Run())
			// limactl start's arguments once it runs, which the start's
			// watch reads from its own goroutine.
			var started atomic.Pointer[[]string]
			l.Processes = func() ([]int, error) { return []int{starter, agent}, nil }
			l.ProcessParent = func(pid int) (int, error) {
				if pid == starter && started.Load() != nil {
					return os.Getpid(), nil
				}
				return starter, nil
			}
			// The hostagent runs once limactl start has started it.
			l.ProcessArgs = func(pid int) ([]string, error) {
				switch a := started.Load(); {
				case a == nil:
					return []string{"/bin/zsh"}, nil
				case pid == starter:
					return *a, nil
				}
				return hostagentArgs(l, pidVM), nil
			}
			l.ProcessStart = func(int) (string, error) { return "1900000000.000000", nil }
			f.do = func(cl call) {
				// Every limactl of the user's, the edit before the start
				// too, runs under the signals' profile.
				if slices.Contains(cl.argv, "edit") || slices.Contains(cl.argv, "start") {
					if !cl.signalsOnly {
						t.Errorf("%q ran without the signals' profile", cl.argv)
					}
				}
				if !slices.Contains(cl.argv, "start") {
					return
				}
				if _, err := os.Lstat(filepath.Join(dir, "vz.pid")); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("vz.pid at the start: %v", err)
				}
				if _, ok, err := platform.TryLockFile(paths.PIDsLock(l.Dirs, pidVM)); ok || err != nil {
					t.Errorf("the pid lock wasn't held: %v", err)
				}
				started.Store(&cl.argv) // limactl, as it runs once sandbox-exec has run it
			}
			if c.exit != 0 {
				f.exit = map[string]int{"limactl start": c.exit}
			}
			p, ok, err := planStart(l.Dirs, []string{"edit", "--start", pidVM.String()})
			if err != nil || !ok {
				t.Fatal(ok, err)
			}
			err = runOwnStart(t.Context(), l, p)
			if e, isExit := errors.AsType[*ExitedError](err); c.exit != 0 && (!isExit || e.Code != c.exit) || c.exit == 0 && err != nil {
				t.Errorf("runOwnStart: %v, want the exit %d", err, c.exit)
			}
			if got := f.lines(); !slices.Equal(got, c.want) {
				t.Errorf("ran %q, want %q", got, c.want)
			}
			b, err := os.ReadFile(l.Dirs.VM(pidVM).Started())
			if c.status == "Running" {
				if !errors.Is(err, os.ErrNotExist) {
					t.Errorf("a record of a VM that ran: %q %v", b, err)
				}
				return
			}
			if want := "102 0 1900000000.000000\n"; string(b) != want {
				t.Errorf("the record %q %v, want %q", b, err, want)
			}
		})
	}
}
