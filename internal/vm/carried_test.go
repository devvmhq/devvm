package vm

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/backend/backendtest"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/vmname"
)

// carriedGuest answers carried.sh in remakeEnv's VMs.
type carriedGuest struct {
	count    string    // what measure prints
	stream   io.Reader // what save sends
	err      error     // what save fails with, once stream is sent
	saving   func()    // runs once save has sent stream
	restored *string   // what restore got, nil for none
	ran      []string  // the commands run, and "home" for the home folder's
}

// carriedEnv is remakeEnv with a VM whose carriedDir g answers for.
func carriedEnv(t *testing.T, g *carriedGuest) (*Env, *backendtest.Fake, *state.VM) {
	t.Helper()
	e, f, st, _ := remakeEnv(t)
	rest := f.ExecFunc
	f.ExecFunc = func(vm vmname.VM, argv []string, o backend.ExecOpts) error {
		if len(argv) == 3 && (argv[2] == homeOut || argv[2] == homeIn) {
			g.ran = append(g.ran, "home")
		}
		if len(argv) != 6 || argv[3] != "devvm-carried" {
			return rest(vm, argv, o)
		}
		if argv[5] != carriedDir || o.Agent != "" {
			t.Errorf("carried.sh on %s, with the agent %q", argv[5], o.Agent)
		}
		g.ran = append(g.ran, argv[4])
		switch argv[4] {
		case "measure":
			_, err := io.WriteString(o.Stdout, g.count)
			return err
		case "save":
			_, err := io.Copy(o.Stdout, g.stream)
			if g.saving != nil {
				g.saving()
			}
			return errors.Join(err, g.err)
		}
		data, err := io.ReadAll(o.Stdin)
		s := string(data)
		g.restored = &s
		return err
	}
	return e, f, st
}

// addDocker runs devvm layer add docker --force, with o's other flags.
func addDocker(t *testing.T, e *Env, o RemakeOptions) error {
	t.Helper()
	o.Force = true
	return Lifecycle{e}.AddLayers(t.Context(), "devvm layer add docker", []string{"docker"}, o)
}

// unchanged checks that a remake refused before it changed anything: the
// VM as it was, nothing recorded and nothing saved.
func unchanged(t *testing.T, e *Env, f *backendtest.Fake, st *state.VM, calls int) {
	t.Helper()
	if ms := f.Methods()[calls:]; slices.Contains(ms, "Stop") || slices.Contains(ms, "Rename") || slices.Contains(ms, "CreateVM") {
		t.Errorf("ran %q", ms)
	}
	after := readState(t, e.Dirs, st.Name())
	if remakePending(after) || after.Image != st.Image {
		t.Errorf("image %s, pending %v", after.Image, remakePending(after))
	}
	if left := savedFiles(t, e, st.Name()); len(left) > 0 {
		t.Errorf("left %q", left)
	}
}

// savedFiles are the files in vm's folder that a remake saves there,
// whole or not.
func savedFiles(t *testing.T, e *Env, vm vmname.VM) []string {
	t.Helper()
	var files []string
	for _, glob := range []string{"home*", ".home*", "carried*", ".carried*"} {
		found, err := filepath.Glob(filepath.Join(e.Dirs.VM(vm).Dir, glob))
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, found...)
	}
	return files
}

// A remake copies the VM's carried files to its new disk, byte for byte,
// from a file only the user can read, before the home folder's copy goes
// in the old VM and after it in the new one, and records that the VM has
// some. A VM with none has nothing saved or restored.
func TestRemakeCarried(t *testing.T) {
	t.Parallel()
	const stream = "a tar stream\x00\xff"
	g := &carriedGuest{count: strconv.Itoa(len(stream)) + "\n", stream: strings.NewReader(stream)}
	e, f, st := carriedEnv(t, g)
	vm := st.Name()
	rest := f.ExecFunc
	f.ExecFunc = func(vm vmname.VM, argv []string, o backend.ExecOpts) error {
		if len(argv) == 6 && argv[4] == "restore" {
			fi, err := os.Stat(e.Dirs.VM(vm).Saved().Carried())
			if err != nil || fi.Mode().Perm() != 0o600 {
				t.Errorf("saved as %v, %v", fi, err)
			}
		}
		return rest(vm, argv, o)
	}
	if err := addDocker(t, e, RemakeOptions{}); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if g.restored == nil || *g.restored != stream {
		t.Errorf("restored %v", g.restored)
	}
	if want := []string{"measure", "save", "home", "home", "restore"}; !slices.Equal(g.ran, want) {
		t.Errorf("ran %q, want %q", g.ran, want)
	}
	if after := readState(t, e.Dirs, vm); !sectionOf[carriedInVM](after, carriedSection).Has || remakePending(after) {
		t.Errorf("carried %+v, pending %v", sectionOf[carriedInVM](after, carriedSection), remakePending(after))
	}
	if left := savedFiles(t, e, vm); len(left) > 0 {
		t.Errorf("left %q", left)
	}

	g = &carriedGuest{count: "0\n"}
	e, _, st = carriedEnv(t, g)
	if err := addDocker(t, e, RemakeOptions{}); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if want := []string{"measure", "home", "home"}; !slices.Equal(g.ran, want) {
		t.Errorf("with none: ran %q, want %q", g.ran, want)
	}
	if sectionOf[carriedInVM](readState(t, e.Dirs, st.Name()), carriedSection).Has {
		t.Error("with none: recorded some")
	}
}

// endless is a stream without end, of zeros.
type endless struct{}

func (endless) Read(p []byte) (int, error) { clear(p); return len(p), nil }

// A VM can't make devvm write more than the room it checked, nor take a
// copy that isn't what the VM counted for a whole one: each refuses the
// remake before anything of the VM changes, with nothing left of the copy.
func TestRemakeCarriedRefused(t *testing.T) {
	t.Parallel()
	const failed = "remake_carried_failed command=devvm layer add docker dir=" + carriedDir
	changed := func(n string) string {
		return "remake_carried_changed command=devvm layer add docker dir=" + carriedDir + " size=" + n
	}
	for _, c := range []struct {
		name, count string
		stream      io.Reader
		err         error
		want        string // "" for a message that names the VM's folder
	}{
		{"more than it counted", "10\n", strings.NewReader("eleven bytes"), nil, changed("10")},
		{"without end", "10\n", endless{}, nil, changed("10")},
		{"less than it counted", "10\n", strings.NewReader("nine byte"), nil, changed("10")},
		{"it fails", "10\n", strings.NewReader("ten bytes."), errors.New("exit 1"), failed},
		{"it's cut short", "10\n", strings.NewReader("ten"), errors.New("exit 255"), failed},
		{"more than there's room for", strconv.Itoa(1<<50) + "\n", endless{}, nil, "disk_low"},
		{"the most there is", "9223372036854775807\n", endless{}, nil, "disk_low"},
		{"more than a count holds", "9223372036854775808\n", endless{}, nil, failed},
		{"not a number", "ten\n", endless{}, nil, failed},
		{"nothing", "\n", endless{}, nil, failed},
		{"below none", "-1\n", endless{}, nil, failed},
		{"a count without end", strings.Repeat("1", carriedCountMax+1), endless{}, nil, failed},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := &carriedGuest{count: c.count, stream: c.stream, err: c.err}
			e, f, st := carriedEnv(t, g)
			e.FreeSpace = func(string) (uint64, error) { return 1 << 40, nil }
			n := len(f.Calls())
			err := addDocker(t, e, RemakeOptions{})
			if got := msg.NamesOf(err); !strings.HasPrefix(got, c.want) {
				t.Errorf("%s, want %s", got, c.want)
			}
			if c.want == "disk_low" && slices.Contains(g.ran, "save") {
				t.Error("saved without the room")
			}
			unchanged(t, e, f, st, n)
		})
	}
}

// An interrupt while the carried files are saved ends the remake with it,
// not with a message of its own, and leaves nothing.
func TestRemakeCarriedInterrupted(t *testing.T) {
	t.Parallel()
	g := &carriedGuest{count: "10\n", stream: strings.NewReader("ten"), err: errors.New("killed")}
	e, f, st := carriedEnv(t, g)
	ctx, cancel := context.WithCancel(t.Context())
	g.saving = cancel
	n := len(f.Calls())
	err := Lifecycle{e}.AddLayers(ctx, "devvm layer add docker", []string{"docker"}, RemakeOptions{Force: true})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("AddLayers: %v", err)
	}
	unchanged(t, e, f, st, n)
}

// The new VM never gets a copy that isn't what was saved: one that's gone
// or of another length fails, and the remake is undone, or once the old
// machine is gone, goes on without one that's gone, after a warning.
func TestRemakeCarriedLost(t *testing.T) {
	t.Parallel()
	g := &carriedGuest{count: "10\n", stream: strings.NewReader("ten bytes.")}
	e, f, st := carriedEnv(t, g)
	vm := st.Name()
	saved := e.Dirs.VM(vm).Saved().Carried()
	rest := f.ExecFunc
	var hurt func() error
	f.ExecFunc = func(vm vmname.VM, argv []string, o backend.ExecOpts) error {
		if len(argv) == 3 && argv[2] == homeIn {
			if err := hurt(); err != nil {
				t.Error(err)
			}
		}
		return rest(vm, argv, o)
	}
	for name, h := range map[string]func() error{
		"gone":    func() error { return os.Remove(saved) },
		"shorter": func() error { return os.Truncate(saved, 9) },
	} {
		hurt, g.stream, g.restored = h, strings.NewReader("ten bytes."), nil
		var cleanups []func(context.Context)
		fake(e).OnCleanup = func(c func(context.Context)) func() {
			i := len(cleanups)
			cleanups = append(cleanups, c)
			return func() { cleanups[i] = nil }
		}
		if err := addDocker(t, e, RemakeOptions{}); msg.NamesOf(err) != "remake_carried_restore_failed dir="+carriedDir+" vm="+vm.String() || g.restored != nil {
			t.Errorf("%s: %v, restored %v", name, msg.NamesOf(err), g.restored)
		}
		for _, c := range slices.Backward(cleanups) {
			if c != nil {
				c(t.Context())
			}
		}
		if after := readState(t, e.Dirs, vm); after.Image != st.Image || remakePending(after) || len(f.Instances) != 1 || len(savedFiles(t, e, vm)) > 0 {
			t.Errorf("%s, undone: image %s, pending %v, machines %v", name, after.Image, remakePending(after), f.Instances)
		}
	}

	// The old machine is gone, deleted by hand.
	hurt = func() error { return nil }
	if err := update(t.Context(), st, remakeSection, func(r *remakeInVM) error {
		*r = remakeInVM{Image: "docker", Command: "devvm layer add docker", Made: true, Carried: 10}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var warned []string
	fake(e).OnWarn = func(m msg.M) { warned = append(warned, m.Names()) }
	if err := (Launch{e}).Up(t.Context(), Options{}); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if want := "remake_carried_lost dir=" + carriedDir + " vm=" + vm.String(); !slices.Contains(warned, want) || g.restored != nil {
		t.Errorf("warned %q, want %s; restored %v", warned, want, g.restored)
	}
	if after := readState(t, e.Dirs, vm); after.Image != "docker" || remakePending(after) {
		t.Errorf("image %s, pending %v", after.Image, remakePending(after))
	}
}

// With --clean-home, the VM is started for its carried files only when its
// state says that it may have some: without that, one that can't boot is
// made again all the same. With it, one that can't boot is kept, after a
// warning that says what it would lose, and one that boots keeps them.
func TestRemakeCarriedCleanHome(t *testing.T) {
	t.Parallel()
	g := &carriedGuest{count: "10\n", stream: strings.NewReader("ten bytes.")}
	e, f, st := carriedEnv(t, g)
	vm := st.Name()
	clean := RemakeOptions{CleanHome: true, NoExport: true}
	broken := errors.New("no boot")
	stop := func() {
		t.Helper()
		if err := f.Stop(t.Context(), vm); err != nil {
			t.Fatal(err)
		}
	}
	var warned []string
	fake(e).OnWarn = func(m msg.M) {
		if strings.HasPrefix(m.Names(), "remake_") {
			warned = append(warned, m.Names())
		}
	}

	// The old machine doesn't boot, and the new one does.
	made := 0
	oldBroken := func(vmname.VM, backend.Want) error {
		if len(f.Instances) == 1 {
			return broken
		}
		made++
		return nil
	}

	stop()
	f.StartErr = oldBroken
	change(t, st, setCarried)
	n := len(f.Calls())
	if err := addDocker(t, e, clean); !errors.Is(err, broken) {
		t.Errorf("some, and no boot: %v", msg.NamesOf(err))
	}
	if want := []string{"remake_carried_unread dir=" + carriedDir + " vm=" + vm.String()}; !slices.Equal(warned, want) {
		t.Errorf("warned %q, want %q", warned, want)
	}
	unchanged(t, e, f, st, n)

	f.StartErr, warned = nil, nil
	if err := addDocker(t, e, clean); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if want := []string{"measure", "save", "restore"}; !slices.Equal(g.ran, want) || *g.restored != "ten bytes." || len(warned) > 0 {
		t.Errorf("some: ran %q, want %q; warned %q", g.ran, want, warned)
	}

	g.ran = nil
	change(t, st, func(st *state.VM) error { return state.SetSection(st, carriedSection, carriedInVM{}) })
	stop()
	f.StartErr = oldBroken
	if err := (Lifecycle{e}).RemoveLayers(t.Context(), "devvm layer rm docker", []string{"docker"}, RemakeOptions{Force: true, CleanHome: true, NoExport: true}); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if len(g.ran) > 0 || made == 0 {
		t.Errorf("none: ran %q, started the new one %d times", g.ran, made)
	}
}

// What a remake saved is deleted before its section goes, so when that
// fails, the next devvm still has the remake to finish, and deletes them.
func TestRemakeEndsOnceItsFilesAreGone(t *testing.T) {
	e, _, st, _ := remakeEnv(t)
	vm := st.Name()
	if err := update(t.Context(), st, remakeSection, func(r *remakeInVM) error {
		*r = remakeInVM{Image: "docker", Command: "devvm layer add docker", Home: true, Done: true}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	stuck := filepath.Join(e.Dirs.VM(vm).Saved().Home(), "stuck")
	if err := os.MkdirAll(stuck, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := (Launch{e}).Up(t.Context(), Options{}); err == nil || !remakePending(readState(t, e.Dirs, vm)) {
		t.Errorf("Up: %v, pending %v", err, remakePending(readState(t, e.Dirs, vm)))
	}
	if err := os.Remove(stuck); err != nil {
		t.Fatal(err)
	}
	if err := (Launch{e}).Up(t.Context(), Options{}); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if left := savedFiles(t, e, vm); len(left) > 0 || remakePending(readState(t, e.Dirs, vm)) {
		t.Errorf("left %q", left)
	}
}
