// Package stubtest is for tests: it puts the stubs (internal/stubtest/stub,
// one binary standing in for each host command devvm runs) first on
// PATH, in place of the host's, with a new folder of their own for one
// test, and reads and writes what they keep there. The stubs find that
// folder in STUB_DIR and log each call they get to STUB_LOG, its calls
// file, one line each, written whole so that stubs running at once never
// mix their lines.
package stubtest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/devvmhq/devvm/internal/exectest"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/stubtest/stubstate"
)

// Stubs is one test's stubs: Dir is their folder, STUB_DIR.
type Stubs struct {
	Dir string
	// bin is the folder of the stubs that New or Apart put first on PATH,
	// and refuse the folder of their refusers (Refusers).
	bin, refuse string
}

// New puts every stub first on PATH for t, or only the ones named, with
// a new folder under /tmp (short, for the sockets some stubs make in it)
// that t's end removes: it sets Vars in t's environment. The stubs that
// run git, on their stand-in VM's files, run it without git's variables
// that pick a repo (NoGitRepo). Like t.Setenv, it's not for a parallel
// test.
func New(t testing.TB, only ...string) *Stubs {
	t.Helper()
	NoGitRepo(t)
	s := Apart(t, only...)
	for _, kv := range s.Vars() {
		k, v, _ := strings.Cut(kv, "=")
		t.Setenv(k, v)
	}
	return s
}

// Apart is New for a parallel test: it changes no environment, and the
// test gives each command that's to reach its stubs Vars, after the rest
// of its environment, without GitEnv's variables for what runs git.
func Apart(t testing.TB, only ...string) *Stubs {
	t.Helper()
	all := Bin(t)
	dir, err := os.MkdirTemp("/tmp", "stub.")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if dir, err = filepath.EvalSymlinks(dir); err != nil {
		t.Fatal(err)
	}
	bin := all
	if len(only) > 0 {
		bin = filepath.Join(dir, "bin")
		if err := os.Mkdir(bin, 0o700); err != nil {
			t.Fatal(err)
		}
		for _, name := range only {
			if err := os.Symlink(Command(t, name), filepath.Join(bin, name)); err != nil {
				t.Fatal(err)
			}
		}
	}
	refuse := filepath.Join(dir, "refuse")
	if err := Refusers(bin, refuse); err != nil {
		t.Fatal(err)
	}
	return &Stubs{Dir: dir, bin: bin, refuse: refuse}
}

// Vars are what has a command run the stubs: STUB_DIR, STUB_LOG, and
// PATH with the stubs first, then their refusers, then the test's own
// PATH as it is now.
func (s *Stubs) Vars() []string {
	return []string{"STUB_DIR=" + s.Dir, "STUB_LOG=" + s.Log(), "PATH=" + strings.Join([]string{s.bin, s.refuse, os.Getenv("PATH")}, string(os.PathListSeparator))}
}

// Bin returns the folder of the stubs: the stub binary, built once (see
// built), and a link to it named for each command it stands in for.
func Bin(t testing.TB) string {
	t.Helper()
	dir, err := built()
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// Command returns the path of the stub for the command name.
func Command(t testing.TB, name string) string {
	t.Helper()
	p := filepath.Join(Bin(t), name)
	if _, err := os.Lstat(p); err != nil {
		t.Fatalf("no stub %s: %v", name, err)
	}
	return p
}

// Names are the commands the stubs in the folder stubs stand in for:
// every entry but the binary itself.
func Names(stubs string) ([]string, error) {
	entries, err := os.ReadDir(stubs)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if e.Name() != "stub" {
			names = append(names, e.Name())
		}
	}
	return names, nil
}

// refuseShim is the stand-in Refusers writes for a stubbed command: it
// never runs the host's own, as a stub folder that's gone, or a stub
// missing from it, would let PATH reach it (/usr/bin/security writing to
// the real Keychain, chflags locking real files).
const refuseShim = "#!/bin/sh\n" +
	"echo \"stubtest: the stub for ${0##*/} is missing from the stubs' folder; refusing to run this machine's own ${0##*/}\" >&2\n" +
	"exit 127\n"

// Refusers writes into dir, which it makes, a shim for each command that
// a stub in stubs stands in for, which fails loudly and runs nothing.
// Put dir on PATH right after stubs, and before the host's folders, so a
// stubbed command never resolves to the host's own.
func Refusers(stubs, dir string) error {
	names, err := Names(stubs)
	if err != nil {
		return err
	}
	if len(names) == 0 {
		return fmt.Errorf("no stubs in %s", stubs)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	for _, n := range names {
		if err := exectest.WriteFile(filepath.Join(dir, n), []byte(refuseShim), 0o700); err != nil {
			return err
		}
	}
	return nil
}

// CheckPath fails, naming the command and where it resolves, unless each
// command that a stub in stubs stands in for resolves into stubs on the
// list of folders path, as a shell finds it.
func CheckPath(path, stubs string) error {
	names, err := Names(stubs)
	if err != nil {
		return err
	}
	for _, n := range names {
		got := ""
		for _, d := range filepath.SplitList(path) {
			p := filepath.Join(d, n)
			if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
				got = p
				break
			}
		}
		if filepath.Dir(got) != filepath.Clean(stubs) {
			return fmt.Errorf("the stubbed command %s resolves to %q on PATH, not the stubs' folder %s", n, got, stubs)
		}
	}
	return nil
}

// Path returns the path of the file name in the stubs' folder.
func (s *Stubs) Path(name string) string { return filepath.Join(s.Dir, name) }

// Log returns the stubs' call log, STUB_LOG.
func (s *Stubs) Log() string { return s.Path("calls") }

// Calls returns the calls the stubs logged, one per line, in order: nil
// for none.
func (s *Stubs) Calls(t testing.TB) []string {
	t.Helper()
	text := strings.TrimSpace(s.Read(t, "calls"))
	if text == "" {
		return nil
	}
	return strings.Split(text, "\n")
}

// Reset forgets the calls logged so far.
func (s *Stubs) Reset(t testing.TB) {
	t.Helper()
	if err := os.Remove(s.Log()); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}

// Touch makes the empty file name in the stubs' folder, the switch a stub
// looks for.
func (s *Stubs) Touch(t testing.TB, name string) {
	t.Helper()
	s.Write(t, name, "")
}

// Write writes content to the file name in the stubs' folder, making the
// folders it's in.
func (s *Stubs) Write(t testing.TB, name, content string) {
	t.Helper()
	p := s.Path(name)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Read returns the file name in the stubs' folder: "" when there's none.
func (s *Stubs) Read(t testing.TB, name string) string {
	t.Helper()
	b, err := os.ReadFile(s.Path(name))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return string(b)
}

// update changes the stubs' state.
func (s *Stubs) update(t testing.TB, fn func(*stubstate.State)) {
	t.Helper()
	if err := stubstate.Update(s.Dir, func(st *stubstate.State) error { fn(st); return nil }); err != nil {
		t.Fatal(err)
	}
}

// state reads the stubs' state.
func (s *Stubs) state(t testing.TB) *stubstate.State {
	t.Helper()
	st, err := stubstate.Read(s.Dir)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// VM has Lima list the instance name in status, with Lima's default size
// unless it has one.
func (s *Stubs) VM(t testing.TB, name, status string) {
	t.Helper()
	s.update(t, func(st *stubstate.State) {
		if in := st.Instances[name]; in != nil {
			in.Status = status
			return
		}
		st.Instances[name] = stubstate.NewInstance(status)
	})
}

// PIDs gives the instance name the pids Lima lists for its hostagent and
// its driver (0: none), as a broken one has.
func (s *Stubs) PIDs(t testing.TB, name string, hostAgent, driver int) {
	t.Helper()
	s.update(t, func(st *stubstate.State) {
		if in := st.Instances[name]; in != nil {
			in.HostAgentPID, in.DriverPID = hostAgent, driver
		}
	})
}

// Size gives the instance name its size: memory and disk in bytes.
func (s *Stubs) Size(t testing.TB, name string, cpus int, memory, disk int64) {
	t.Helper()
	s.update(t, func(st *stubstate.State) {
		in := st.Instances[name]
		if in == nil {
			t.Fatalf("no instance %s", name)
		}
		in.CPUs, in.Memory, in.Disk = cpus, memory, disk
	})
}

// VMs returns Lima's instances, "NAME STATUS" each, sorted.
func (s *Stubs) VMs(t testing.TB) []string {
	t.Helper()
	var out []string
	for name, in := range s.state(t).Instances {
		if in.Status != "" {
			out = append(out, name+" "+in.Status)
		}
	}
	slices.Sort(out)
	return out
}

// SetKeychain saves value as the Keychain's item for account.
func (s *Stubs) SetKeychain(t testing.TB, account, value string) {
	t.Helper()
	s.update(t, func(st *stubstate.State) { st.Keychain[account] = value })
}

// Keychain returns the Keychain's item for account, and whether there's
// one.
func (s *Stubs) Keychain(t testing.TB, account string) (string, bool) {
	t.Helper()
	v, ok := s.state(t).Keychain[account]
	return v, ok
}

// ExecRunner runs commands as they are, here the stubs: it's a backend's
// runner (Run, Output, Attach) with no run log or status line. Off macOS,
// a command a test of macOS's backend wraps in sandbox-exec, which only
// macOS has, runs without it (unsandboxed).
type ExecRunner struct{}

// Run runs cmd; step goes nowhere.
func (ExecRunner) Run(_ context.Context, _ msg.M, cmd *exec.Cmd) error {
	return unsandboxed(cmd).Run()
}

// unsandboxed is cmd without sandbox-exec and its profile (-p PROFILE or
// -f FILE) before the program it runs, off macOS.
func unsandboxed(cmd *exec.Cmd) *exec.Cmd {
	if runtime.GOOS == "darwin" || filepath.Base(cmd.Path) != "sandbox-exec" || len(cmd.Args) < 4 {
		return cmd
	}
	cmd.Path, cmd.Args = cmd.Args[3], cmd.Args[3:]
	return cmd
}

// Output runs cmd and returns its standard output.
func (ExecRunner) Output(cmd *exec.Cmd) ([]byte, error) { return cmd.Output() }

// Attach runs cmd on the streams already set on it, as Run does.
func (ExecRunner) Attach(cmd *exec.Cmd) error { return unsandboxed(cmd).Run() }
