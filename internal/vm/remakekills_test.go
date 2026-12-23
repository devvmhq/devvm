package vm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/backend/backendtest"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/vmname"
)

// machineDisk is what a machine's disk has of what a remake keeps: its
// home folder, as copyHome writes it, and its carriedDir's tar stream.
type machineDisk struct{ home, carried string }

// killable is the fake backend with a disk for each machine, which calls
// at before and after everything it changes, and halfway through every copy:
// wherever a devvm that's killed can leave things.
type killable struct {
	*backendtest.Fake
	disks map[vmname.VM]machineDisk
	repos string // the folder that holds the clone of the VM by its name
	at    func(where string)
	fails string // the step that fails, as at has it, "" for none
}

// step runs do between two calls of at.
func (k *killable) step(name string, do func() error) error {
	k.at("before " + name)
	if k.fails != "" && strings.HasPrefix(name, k.fails) {
		return errors.New("failed: " + name)
	}
	if err := do(); err != nil {
		return err
	}
	k.at("after " + name)
	return nil
}

func (k *killable) Stop(ctx context.Context, vm vmname.VM) error {
	return k.step("Stop", func() error { return k.Fake.Stop(ctx, vm) })
}

func (k *killable) Start(ctx context.Context, vm vmname.VM, w backend.Want, c backend.Confinement) error {
	return k.step("Start", func() error { return k.Fake.Start(ctx, vm, w, c) })
}

func (k *killable) CreateVM(ctx context.Context, img string, spec backend.VMSpec) error {
	return k.step("CreateVM", func() error {
		k.disks[spec.Name] = machineDisk{}
		if err := errors.Join(os.RemoveAll(k.repos), k.Fake.CreateVM(ctx, img, spec)); err != nil {
			return err
		}
		k.partial(spec.Name, true)
		k.at("halfway through CreateVM")
		k.partial(spec.Name, false)
		return nil
	})
}

// partial makes vm's instance partial, or whole again.
func (k *killable) partial(vm vmname.VM, partial bool) {
	if in, ok := k.Instances[vm]; ok {
		in.Partial = partial
		k.Instances[vm] = in
	}
}

func (k *killable) Delete(ctx context.Context, vm vmname.VM) error {
	return k.step("Delete", func() error {
		if _, ok := k.Instances[vm]; ok {
			k.disks[vm] = machineDisk{}
			k.partial(vm, true)
			k.at("halfway through Delete")
		}
		delete(k.disks, vm)
		return errors.Join(os.RemoveAll(k.reposOf(vm)), k.Fake.Delete(ctx, vm))
	})
}

// Rename is one step, as the interface has it: it has no halfway.
func (k *killable) Rename(ctx context.Context, vm, to vmname.VM) error {
	return k.step("Rename", func() error {
		if err := k.Fake.Rename(ctx, vm, to); err != nil {
			return err
		}
		k.disks[to] = k.disks[vm]
		delete(k.disks, vm)
		if err := os.Rename(k.reposOf(vm), k.reposOf(to)); !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	})
}

// reposOf is where vm's clone is kept: in repos, but a machine set aside
// has its own beside it.
func (k *killable) reposOf(vm vmname.VM) string {
	if _, ok := vm.Aside(); ok {
		return k.repos
	}
	return k.repos + ".aside"
}

func (k *killable) Exec(ctx context.Context, vm vmname.VM, argv []string, o backend.ExecOpts) error {
	disk := k.disks[vm]
	switch {
	case len(argv) == 3 && argv[2] == homeOut:
		return k.step("home save", func() error { return k.send(o.Stdout, "home save", disk.home) })
	case len(argv) == 3 && argv[2] == homeIn:
		return k.step("home restore", func() error {
			return k.receive(o.Stdin, "home restore", func(s string) { disk.home = s; k.disks[vm] = disk })
		})
	case len(argv) == 6 && argv[3] == "devvm-carried" && argv[4] == "measure":
		_, err := io.WriteString(o.Stdout, strconv.Itoa(len(disk.carried))+"\n")
		return err
	case len(argv) == 6 && argv[3] == "devvm-carried" && argv[4] == "save":
		return k.step("carried save", func() error { return k.send(o.Stdout, "carried save", disk.carried) })
	case len(argv) == 6 && argv[3] == "devvm-carried" && argv[4] == "restore":
		return k.step("carried restore", func() error {
			return k.receive(o.Stdin, "carried restore", func(s string) { disk.carried = s; k.disks[vm] = disk })
		})
	}
	return k.Fake.Exec(ctx, vm, argv, o)
}

func (k *killable) send(w io.Writer, name, data string) error {
	half := len(data) / 2
	if _, err := io.WriteString(w, data[:half]); err != nil {
		return err
	}
	k.at("halfway through " + name)
	_, err := io.WriteString(w, data[half:])
	return err
}

func (k *killable) receive(r io.Reader, name string, put func(string)) error {
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	put(string(data[:len(data)/2]))
	k.at("halfway through " + name)
	put(string(data))
	return nil
}

// world is all that a killed devvm leaves: the machines, their disks, and
// the test's folders, copied to dir.
type world struct {
	path      string // how the devvms before got here
	instances map[vmname.VM]backend.Instance
	disks     map[vmname.VM]machineDisk
	dir       string
}

// killCase is a remake to kill.
type killCase struct {
	clone     string // the mode it switches to, "" for devvm layer add
	cleanHome bool
	carried   string
	fails     string // the step of the first devvm's that fails, so it's undone
	cut       bool   // its clone's copy didn't finish (cutCopy)
}

// String names c for its test: part of its folder's path, which can hold
// no comma.
func (c killCase) String() string {
	s := "layer"
	if c.clone != "" {
		s = "clone-" + c.clone
	}
	if c.cleanHome {
		s += "-clean"
	}
	if c.carried != "" {
		s += "-carried"
	}
	if c.cut {
		s += "-cut"
	}
	if c.fails != "" {
		s += "-fails-" + strings.ReplaceAll(c.fails, " ", "-")
	}
	return s
}

// A remake that's killed anywhere is finished by the devvms after it, and
// so is one that they're killed in again: every state that some run of
// killed devvms can leave is resumed. In each one, some machine has the
// VM's home folder and its carried files whole, or once the new one is the
// VM and its home is the image's, the carried files. What's left at the end
// is one machine that has them, made as asked, and nothing saved.
//
// devvm clone off of a VM whose clone's copy was cut short, killed around
// any of the backend's steps (killable) or failing at one, also has, until
// the new machine is the VM, what the next launch needs to finish the copy
// (killRun.at), and wherever the VM is the old machine again, the next
// launch finishes it (killRun.resume).
//
// They're the package's longest tests, so this one isn't parallel: its
// cases run side by side while no other test runs, each with the cases
// that fail after it, as those resume only the states no case before them
// left.
func TestRemakeKilledAnywhere(t *testing.T) {
	const stream = "the tar stream of the carried folder"
	all := []string{"carried save", "home save", "Stop", "Rename", "CreateVM", "Start", "home restore", "carried restore", "Delete"}
	for _, clone := range []string{"", CloneOn, CloneOff} {
		for _, clean := range []bool{false, true} {
			for _, carried := range []string{"", stream} {
				var fails []string
				if clone == "" && !clean && carried != "" {
					// A remake that fails is undone, which can be killed too.
					fails = all
				}
				killFamily(t, killCase{clone: clone, cleanHome: clean, carried: carried}, 10, fails)
			}
		}
	}
	cut := slices.DeleteFunc(slices.Clone(all), func(s string) bool { return strings.HasPrefix(s, "carried ") })
	killFamily(t, killCase{clone: CloneOff, cut: true}, 0, cut)
}

// killFamily runs c, in parallel, then c failing at each of fails in
// turn, each after the one before it, with what it saw: it resumes only
// the states none of them left. c resumes least states at the least.
func killFamily(t *testing.T, c killCase, least int, fails []string) {
	t.Run(c.String(), func(t *testing.T) {
		t.Parallel()
		seen := map[string]bool{}
		if n := killEverywhere(t, c, seen); n < least {
			t.Errorf("resumed %d states only", n)
		}
		for _, c.fails = range fails {
			t.Run("fails-"+strings.ReplaceAll(c.fails, " ", "-"), func(t *testing.T) { killEverywhere(t, c, seen) })
		}
	})
}

// cutCopy leaves the copy of st's VM's clone at dir in the VM as a VM
// killed in its checkout does (cutAgain): the file it hadn't written yet,
// a, and the index, which goes in last, missing.
func cutCopy(t *testing.T, st *state.VM, dir string) {
	t.Helper()
	cutAgain(t, dir)
	if err := errors.Join(os.Remove(filepath.Join(dir, "a")), os.Remove(filepath.Join(dir, ".git", "index"))); err != nil {
		t.Fatal(err)
	}
	change(t, st, func(st *state.VM) error {
		return edit(st, cloneSection, func(c *cloneInVM) error { c.Made.Seeded = false; return nil })
	})
}

// killRun is a killCase's VM and the states found so far.
type killRun struct {
	killCase
	t     *testing.T
	e     *Env
	k     *killable
	vm    vmname.VM
	home  string
	roots []string // the folders a state has: the sandbox and the guest's clone
	seen  map[string]bool
	queue []world
	path  string // the current devvm's
	log   runLog // the current devvm's run log
}

// runLog is a run log that the goroutines of a command write at once, as
// a transfer's output and its errors do.
type runLog struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *runLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

// take returns what the log has, and empties it for the next devvm.
func (l *runLog) take() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.b.String()
	l.b.Reset()
	return s
}

// failure says how the current devvm failed with err: its message's
// names, each cause under it, which the names leave out, and its run log,
// which has what the VM's commands said.
func (r *killRun) failure(err error) string {
	var causes []string
	for c := errors.Unwrap(err); c != nil; c = errors.Unwrap(c) {
		causes = append(causes, msg.NamesOf(c))
	}
	return fmt.Sprintf("%s, because %q; its run log:\n%s", msg.NamesOf(err), causes, r.log.take())
}

// killEverywhere runs c, then resumes every state it can leave that isn't
// in seen, and those they leave, and returns how many.
func killEverywhere(t *testing.T, c killCase, seen map[string]bool) int {
	e, f, vmfs := cloneEnv(t)
	if c.cut {
		if err := os.WriteFile(filepath.Join(e.Dir, "a"), []byte("one\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		gitIn(t, e.Dir, "add", "a")
		gitIn(t, e.Dir, "commit", "-q", "-m", "a")
	}
	st := existingVM(t, e, Options{Network: "open", Clone: c.clone == CloneOff})
	if c.cut {
		cutCopy(t, st, vmfs+e.Dir)
	}
	var home bytes.Buffer
	if err := copyHome(bytes.NewReader(homeFiles(t, ".bash_history", "ls\n", "notes/", "", "notes/a", strings.Repeat("kept\n", 100))), &home, nil, homeNamesMax); err != nil {
		t.Fatal(err)
	}
	if c.carried != "" {
		change(t, st, setCarried)
	}
	r := &killRun{
		killCase: c, t: t, e: e, vm: st.Name(), home: home.String(), seen: seen,
		roots: []string{filepath.Dir(e.Dirs.Data), filepath.Dir(vmfs)},
	}
	r.k = &killable{
		Fake: f, repos: vmfs, at: r.at, fails: c.fails,
		disks: map[vmname.VM]machineDisk{st.Name(): {home: home.String(), carried: c.carried}},
	}
	reg, err := backend.NewRegistry(r.k)
	if err != nil {
		t.Fatal(err)
	}
	reg.NewVMs = "fake"
	e.Registry = reg
	fake(e).Log = &r.log
	var cleanups []func(context.Context)
	fake(e).OnCleanup = func(undo func(context.Context)) func() {
		i := len(cleanups)
		cleanups = append(cleanups, undo)
		// What a cleanup was for is done: a saved file has its name.
		return func() { cleanups[i] = nil; r.at("a cleanup's end") }
	}

	err = r.command()
	if c.fails == "" && err != nil {
		t.Fatal(r.failure(err))
	}
	if c.fails != "" {
		if err == nil {
			t.Fatal("didn't fail")
		}
		r.path += " (failed)"
		for _, undo := range slices.Backward(cleanups) {
			if undo != nil {
				undo(t.Context())
			}
		}
		r.at("undone")
		if c.cut {
			// Resumed though seen: what seen compares has nothing of the
			// clone's disk or of the repo's remotes. The next launch would
			// add a lost remote itself, so the undo's is checked first.
			if _, ok := remoteURL(t.Context(), e.Dir, "devvm"); !ok && !r.made(readState(t, e.Dirs, r.vm)) {
				t.Errorf("%s: the undo left the repo without its remote", r.path)
			}
			r.queue = append(r.queue, r.left(r.path+" > undone"))
		}
	}
	r.k.fails = ""
	if c.fails == "" {
		r.finished()
	}
	n := 0
	for ; len(r.queue) > 0 && !t.Failed(); n++ {
		w := r.queue[0]
		r.queue = r.queue[1:]
		r.resume(w)
	}
	t.Logf("resumed %d states", n)
	return n
}

// command is the remake, as the user types it.
func (r *killRun) command() error {
	o := RemakeOptions{Force: true, CleanHome: r.cleanHome, NoCloneCheck: true, NoWorktreeCheck: true}
	if r.clone != "" {
		return Lifecycle{r.e}.SetClone(r.t.Context(), "devvm clone "+r.clone, r.clone, o)
	}
	return Lifecycle{r.e}.AddLayers(r.t.Context(), "devvm layer add docker", []string{"docker"}, o)
}

// made reports whether the VM is what command makes it.
func (r *killRun) made(st *state.VM) bool {
	if r.clone != "" {
		return isClone(st) == (r.clone == CloneOn)
	}
	return st.Image == "docker"
}

// at checks what a devvm killed here would leave, and queues it to be
// resumed when it's new.
func (r *killRun) at(where string) {
	t := r.t
	t.Helper()
	path := r.path + " > " + where
	st := readState(t, r.e.Dirs, r.vm)
	p := sectionOf[remakeInVM](st, remakeSection)
	if !slices.ContainsFunc(slices.Collect(maps.Keys(r.k.disks)), func(vm vmname.VM) bool {
		d := r.k.disks[vm]
		return d.carried == r.carried && (d.home == r.home || r.cleanHome && (p.Done || r.made(st) && !remakePending(st)))
	}) {
		t.Errorf("%s: no machine has all of the VM's files", path)
	}
	c := sectionOf[cloneInVM](st, cloneSection)
	if r.cut && !p.Done && (remakePending(st) || !r.made(st)) && c.Made.Remote != "devvm" {
		t.Errorf("%s: the clone's record is %+v", path, c)
	}
	key := []string{fmt.Sprintf("image=%s clone=%v copied=%v remake=%s/%v/%v carried=%d has=%v", st.Image, c.On, c.Made.Seeded, p.Image, p.Made, p.Done, p.Carried,
		sectionOf[carriedInVM](st, carriedSection).Has)}
	aside := false
	for vm, d := range r.k.disks {
		// The machine's part, not its name, which another test's VM of the
		// same case doesn't share.
		part := "vm"
		if vm != r.vm {
			part, aside = "aside", true
		}
		in := r.k.Instances[vm]
		key = append(key, fmt.Sprintf("%s %s partial=%v home=%d carried=%d", part, in.Status, in.Partial, len(d.home), len(d.carried)))
	}
	for _, f := range r.saved() {
		fi, err := os.Stat(f)
		if err != nil {
			t.Fatal(err)
		}
		name := filepath.Base(f)
		if i := strings.LastIndex(name, "-"); i > 0 { // a temporary file's random end
			name = name[:i]
		}
		key = append(key, fmt.Sprintf("%s=%d", name, fi.Size()))
	}
	slices.Sort(key)
	k := strings.Join(key, "\n")
	if r.seen[k] {
		return
	}
	r.seen[k] = true
	r.queue = append(r.queue, r.left(path))
	if saved := r.saved(); len(saved) > 0 && remakePending(st) && !aside && (p.Done || !p.Made) {
		// What clear leaves when it's killed between deleting what was
		// saved and ending the remake, which nothing calls at between.
		w := r.left(path + " > saved files deleted")
		for _, f := range saved {
			if err := os.Remove(filepath.Join(w.dir, "0", strings.TrimPrefix(f, r.roots[0]))); err != nil {
				t.Fatal(err)
			}
		}
		r.queue = append(r.queue, w)
	}
}

// left is what a devvm killed now leaves.
func (r *killRun) left(path string) world {
	w := world{path: path, instances: maps.Clone(r.k.Instances), disks: maps.Clone(r.k.disks), dir: r.t.TempDir()}
	for i, root := range r.roots {
		copyWorld(r.t, root, filepath.Join(w.dir, strconv.Itoa(i)))
	}
	return w
}

// saved are the files of the VM's folder that a remake saves there.
func (r *killRun) saved() []string {
	var files []string
	for _, glob := range []string{"home*", ".home*", "carried*", ".carried*"} {
		found, err := filepath.Glob(filepath.Join(r.e.Dirs.VM(r.vm).Dir, glob))
		if err != nil {
			r.t.Fatal(err)
		}
		files = append(files, found...)
	}
	return files
}

// resume runs the next devvm where w was left, and the command again when
// that was before the remake was recorded, then checks the end.
func (r *killRun) resume(w world) {
	t := r.t
	for i, root := range r.roots {
		copyWorld(t, filepath.Join(w.dir, strconv.Itoa(i)), root)
	}
	r.k.Instances, r.k.disks, r.path = maps.Clone(w.instances), maps.Clone(w.disks), w.path+" | devvm"
	r.log.take() // the devvms' before this one's
	if err := (Launch{r.e}).Up(t.Context(), Options{}); err != nil {
		t.Errorf("%s: %s", r.path, r.failure(err))
		return
	}
	if st := readState(t, r.e.Dirs, r.vm); !r.made(st) {
		if remakePending(st) {
			t.Errorf("%s: still pending", r.path)
		}
		if r.cut {
			_, err := os.Stat(filepath.Join(r.k.repos+r.e.Dir, "a"))
			_, remote := remoteURL(t.Context(), r.e.Dir, "devvm")
			if !sectionOf[cloneInVM](st, cloneSection).Made.Seeded || err != nil || !remote {
				t.Errorf("%s: the clone's copy isn't finished: %v, its remote %v", r.path, err, remote)
			}
		}
		r.path += " | again"
		r.log.take()
		if err := r.command(); err != nil {
			t.Errorf("%s: %s", r.path, r.failure(err))
			return
		}
	}
	r.finished()
}

// finished checks a remake's end.
func (r *killRun) finished() {
	t := r.t
	t.Helper()
	st := readState(t, r.e.Dirs, r.vm)
	if !r.made(st) || remakePending(st) || sectionOf[carriedInVM](st, carriedSection).Has != (r.carried != "") {
		t.Errorf("%s: image %s, clone %v, pending %v, carried %+v", r.path, st.Image, isClone(st), remakePending(st), sectionOf[carriedInVM](st, carriedSection))
	}
	want := machineDisk{home: r.home, carried: r.carried}
	if r.cleanHome {
		want.home = ""
	}
	if len(r.k.Instances) != 1 || len(r.k.disks) != 1 || r.k.disks[r.vm] != want {
		t.Errorf("%s: machines %v, whose disks are %q", r.path, slices.Collect(maps.Keys(r.k.Instances)), r.k.disks)
	}
	if left := r.saved(); len(left) > 0 {
		t.Errorf("%s: left %q", r.path, left)
	}
}

// copyWorld makes the folder to what from is: its folders, files and
// links, each file only the user's. A folder that's in both stays the one
// it is, as devvm knows a project folder by its inode. A socket stays
// behind, as a killed devvm's has no server.
func copyWorld(t *testing.T, from, to string) {
	t.Helper()
	err := filepath.WalkDir(to, func(p string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil // a new copy's folder
		} else if err != nil {
			return err
		}
		if fi, err := os.Lstat(from + strings.TrimPrefix(p, to)); d.IsDir() && err == nil && fi.IsDir() {
			return nil
		}
		if err := os.RemoveAll(p); err != nil || !d.IsDir() { //nolint:gosec // G122: the test's own folder, which nothing else changes
			return err
		}
		return fs.SkipDir
	})
	if err != nil {
		t.Fatal(err)
	}
	err = filepath.WalkDir(from, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		dst := to + strings.TrimPrefix(p, from)
		fi, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case fi.IsDir():
			return os.MkdirAll(dst, fi.Mode().Perm()|0o700) //nolint:gosec // G122: the test's own folder, which nothing else changes
		case fi.Mode()&fs.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			return os.Symlink(target, dst) //nolint:gosec // G122: as above
		case !fi.Mode().IsRegular():
			return nil
		}
		data, err := os.ReadFile(p) //nolint:gosec // the test's own files
		if err != nil {
			return err
		}
		return os.WriteFile(dst, data, 0o600) //nolint:gosec // G122: as above
	})
	if err != nil {
		t.Fatal(err)
	}
}
