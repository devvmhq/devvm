package vm

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/project"
	"github.com/devvmhq/devvm/internal/shell"
	"github.com/devvmhq/devvm/internal/skiptest"
	"github.com/devvmhq/devvm/internal/vmname"
)

// A folder's path inside /tmp, /var/tmp, /run or /dev, whose files don't
// last in a VM, is in the folder it names; any other path, a folder
// that only starts with the same letters, and those folders themselves
// are in none.
func TestEmptiedDir(t *testing.T) {
	for dir, want := range map[string]string{
		"/tmp/web":             "/tmp",
		"/tmp/a/b":             "/tmp",
		"/var/tmp/web":         "/var/tmp",
		"/run/user/1000/web":   "/run",
		"/dev/shm/web":         "/dev",
		"/tmp":                 "",
		"/var/tmp":             "",
		"/tmpfiles/web":        "",
		"/private/tmp/web":     "",
		"/home/u/src/web":      "",
		"/var/lib/web":         "",
		"/private/var/tmp/web": "",
	} {
		if got := emptiedDir(dir); got != want {
			t.Errorf("emptiedDir(%s) = %q, want %q", dir, got, want)
		}
	}
}

// A --clone VM whose folder is in /tmp gets its clone kept on its disk:
// the mount runs in the VM, at the folder's path, at every start, even
// when its clone isn't made yet. One in a folder that lasts, or a VM
// that mounts its folder, runs nothing.
func TestKeepCloneRuns(t *testing.T) {
	t.Parallel()
	e, f, _ := cloneEnv(t)
	st := existingVM(t, e, Options{Network: "open", Clone: true})
	for _, tc := range []struct {
		dir   string
		clone bool
		want  bool
	}{
		{"/tmp/web", true, true},
		{"/var/tmp/web", true, true},
		{"/home/u/web", true, false},
		{"/tmp/web", false, false},
	} {
		if !tc.clone {
			if err := update(t.Context(), st, cloneSection, func(c *cloneInVM) error { *c = cloneInVM{}; return nil }); err != nil {
				t.Fatal(err)
			}
		}
		f.ExecFunc = nil
		before := len(f.Calls())
		tg := &target{f: project.Folder{Dir: tc.dir, Name: st.Name()}, st: st, b: f}
		if err := (clones{e}).keepClone(t.Context(), tg); err != nil {
			t.Fatalf("%s: %v", tc.dir, msg.NamesOf(err))
		}
		var ran []string
		for _, c := range f.Calls()[before:] {
			if c.Method == "Exec" {
				ran = append(ran, strings.Join(c.Args[1].([]string), " "))
			}
		}
		want := []string(nil)
		if tc.want {
			want = []string{"sh -c " + keepScript + " sh " + tc.dir}
		}
		if !slices.Equal(ran, want) {
			t.Errorf("%s (clone %v): ran %q, want %q", tc.dir, tc.clone, ran, want)
		}
	}
}

// keepScript, run by sh with its store in a temp folder and sudo a
// stand-in that records what it runs and the mount: an empty or missing
// path gets the mount, a path that holds files is kept (keptMark), or,
// with the store holding files too, said hidden (hiddenMark), as is a
// path it can't list; the path that's the store already, or a link to
// it, gets nothing. Every check runs through sudo, as the mount does.
func TestKeepScript(t *testing.T) {
	root := t.TempDir()
	store := filepath.Join(root, "store")
	script := strings.Replace(keepScript, "s="+cloneStore, "s="+shell.Quote(store), 1)
	var sudoed []string
	run := func(ws string) (string, string) {
		t.Helper()
		log, ran := filepath.Join(root, "sudo.log"), filepath.Join(root, "ran.log")
		_ = os.Remove(log)
		_ = os.Remove(ran)
		// sudo notes each command, runs it, and records mount without
		// running it.
		// One without -n, which could ask for a password, notes no-n.
		sudo := `sudo() { if [ "$1" = -n ]; then shift; else echo no-n >> ` + shell.Quote(ran) + `; fi; echo "$1" >> ` + shell.Quote(ran) + `; if [ "$1" = mount ]; then echo "$*" >> ` + shell.Quote(log) + `; else "$@"; fi; }` + "\n"
		if runtime.GOOS == "darwin" {
			// macOS's stat has no -c: stat [-L] -c %d:%i -- PATH as -f,
			// following a link only when the script asks.
			sudo += `stat() { L=; if [ "$1" = -L ]; then L=-L; shift; fi; command stat $L -f %d:%i "$4"; }` + "\n"
		}
		out, err := exec.CommandContext(t.Context(), "sh", "-c", sudo+script, "sh", ws).CombinedOutput() //nolint:gosec // the test's own script
		if err != nil {
			t.Fatalf("%s: %v\n%s", ws, err, out)
		}
		b, _ := os.ReadFile(log) //nolint:gosec // the test's own log, in its temp folder
		r, _ := os.ReadFile(ran) //nolint:gosec // the test's own log, in its temp folder
		sudoed = strings.Fields(string(r))
		return strings.TrimSpace(string(out)), strings.TrimSpace(string(b))
	}
	ws := filepath.Join(root, "tmp", "web")
	if out, mount := run(ws); out != "" || mount != "mount -o bind -- "+store+" "+ws {
		t.Errorf("a missing path: printed %q, mounted %q", out, mount)
	}
	for _, c := range []string{"stat", "test", "mkdir", "chown", "mount"} {
		if !slices.Contains(sudoed, c) {
			t.Errorf("%s didn't run through sudo: %q", c, sudoed)
		}
	}
	if slices.Contains(sudoed, "no-n") {
		t.Errorf("a sudo could ask for a password: %q", sudoed)
	}
	if err := os.WriteFile(filepath.Join(ws, "a"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, mount := run(ws); out != keptMark || mount != "" {
		t.Errorf("a path with files: printed %q, mounted %q", out, mount)
	}
	if err := os.WriteFile(filepath.Join(store, "b"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, mount := run(ws); out != hiddenMark || mount != "" {
		t.Errorf("files at the path and in the store: printed %q, mounted %q", out, mount)
	}
	if !slices.Contains(sudoed, "ls") || slices.Contains(sudoed, "no-n") {
		t.Errorf("ls didn't run through sudo, or a sudo could ask for a password: %q", sudoed)
	}
	if out, mount := run(store); out != "" || mount != "" {
		t.Errorf("the store itself: printed %q, mounted %q", out, mount)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(store, link); err != nil {
		t.Fatal(err)
	}
	if out, mount := run(link); out != "" || mount != "" {
		t.Errorf("a link to the store: printed %q, mounted %q", out, mount)
	}
	// A path it can't list may hold files: never mounted over, and said
	// hidden even with the store empty, never kept as an older clone.
	if err := os.Remove(filepath.Join(store, "b")); err != nil {
		t.Fatal(err)
	}
	shut := filepath.Join(root, "shut")
	if err := os.Mkdir(shut, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(shut, 0o700) }) //nolint:gosec // the test's own folder, made removable again
	if os.Geteuid() == 0 {
		skiptest.Skip(t, skiptest.Root(), "its last checks need a path it can't list, and root lists a folder of mode 0")
	}
	if out, mount := run(shut); out != hiddenMark || mount != "" {
		t.Errorf("a path it can't list: printed %q, mounted %q", out, mount)
	}
	// Files at the path and a store it can't list, which may hold the
	// clone: hidden, never kept as an older clone.
	if err := os.Chmod(store, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(store, 0o700) }) //nolint:gosec // the test's own folder, made removable again
	if out, mount := run(ws); out != hiddenMark || mount != "" {
		t.Errorf("files at the path, a store it can't list: printed %q, mounted %q", out, mount)
	}
}

// A clone an older devvm made at the folder's path itself stays there,
// and the user is warned that it can be lost (clone_in_emptied); a
// mount that fails fails the start (clone_keep_failed).
func TestKeepCloneAnswers(t *testing.T) {
	t.Parallel()
	e, f, _ := cloneEnv(t)
	st := existingVM(t, e, Options{Network: "open", Clone: true})
	tg := &target{f: project.Folder{Dir: "/tmp/web", Name: st.Name()}, st: st, b: f}

	f.ExecFunc = func(_ vmname.VM, _ []string, o backend.ExecOpts) error {
		_, err := io.WriteString(o.Stdout, keptMark+"\n")
		return err
	}
	var said msg.Recorder
	fake(e).OnWarn = said.Add
	if err := (clones{e}).keepClone(t.Context(), tg); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if want := "clone_in_emptied dir=/tmp/web emptied=/tmp vm=" + st.Name().String(); !slices.Contains(said.Names(), want) {
		t.Errorf("said %q, want %q", said.Names(), want)
	}

	// Files at the path while the store holds the clone: the start fails,
	// naming both, never a warning to make the VM again, with the VM's
	// ssh config entry written for the way out, ssh by its name.
	f.ExecFunc = func(_ vmname.VM, _ []string, o backend.ExecOpts) error {
		_, err := io.WriteString(o.Stdout, hiddenMark+"\n")
		return err
	}
	if err := os.Remove(e.Dirs.SSHConfig()); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if err := (clones{e}).keepClone(t.Context(), tg); msg.IDOf(err) != "clone_hidden" {
		t.Errorf("files over the kept clone: %v", msg.NamesOf(err))
	}
	if b, err := os.ReadFile(e.Dirs.SSHConfig()); err != nil || !strings.Contains(string(b), st.Name().String()) {
		t.Errorf("no ssh config entry for the way out: %v\n%s", err, b)
	}

	f.ExecFunc = func(vmname.VM, []string, backend.ExecOpts) error { return errors.New("mount failed") }
	err := (clones{e}).keepClone(t.Context(), tg)
	if got := msg.IDOf(err); got != "clone_keep_failed" {
		t.Errorf("a failed mount: %v", msg.NamesOf(err))
	}
}

// A clone that can't be mounted at the folder's path fails rm's check
// as it is: the VM started, so there's no clone_check_not_started and no
// way out that skips the check, and nothing's said twice.
func TestNotStartedKeepsCloneMount(t *testing.T) {
	e, _, _ := cloneEnv(t)
	var said msg.Recorder
	fake(e).OnWarn = said.Add
	w := workCheck{clones: clones{e}, command: "devvm rm"}
	vm := vmname.VM("devvm-web-00000000000000")
	for _, err := range []error{
		msg.CloneHidden("/tmp/web", cloneStore, vm),
		backend.Logged(msg.CloneKeepFailed("/tmp/web", vm)),
	} {
		got := w.notStarted(t.Context(), vm, false, err)
		if msg.NamesOf(got) != msg.NamesOf(err) {
			t.Errorf("%v: got %v", msg.NamesOf(err), msg.NamesOf(got))
		}
	}
	if len(said.Names()) != 0 {
		t.Errorf("said %q", said.Names())
	}
}
