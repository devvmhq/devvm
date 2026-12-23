package vm

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/vmname"
)

// otherWeb makes a third VM beside e's, for a folder also named web in
// parent/other, so web names two VMs.
func otherWeb(t *testing.T, e *Env, parent string) vmname.VM {
	t.Helper()
	o := *e
	wire(&o)
	o.Dir = filepath.Join(parent, "other", "web")
	if err := os.MkdirAll(o.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := (Launch{&o}).Up(t.Context(), Options{Network: "open"}); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	vm, err := (finder{&o}).folderVM(o.Dir)
	if err != nil || vm == "" {
		t.Fatalf("no VM for %s: %v", o.Dir, err)
	}
	t.Cleanup(func() { o.Proxy.Stop(vm) })
	return vm
}

// unreadable runs check while dir, a test's own folder, can't be read,
// as code in a VM that mounts it could leave it, then makes it readable
// again; root reads it all the same, so check doesn't run as root.
func unreadable(t *testing.T, dir string, check func()) {
	t.Helper()
	restore := func() error { return os.Chmod(dir, 0o700) } //nolint:gosec // a test's own folder, which its owner must open again
	t.Cleanup(func() { _ = restore() })
	if err := os.Chmod(dir, 0); err != nil {
		t.Fatal(err)
	}
	if os.Getuid() != 0 {
		check()
	}
	if err := restore(); err != nil {
		t.Fatal(err)
	}
}

// resolve finds a VM given on a command line by its name, its ssh alias,
// its folder's name byte for byte, or its folder's path (relative, through
// a link, or gone), from any folder; it refuses a name that matches none,
// a near miss included, and one that matches more than one VM, whatever
// forms matched them, naming each with its folder.
func TestResolveVM(t *testing.T) {
	t.Parallel()
	e, _, _ := upEnv(t, allNative())
	web := existingVM(t, e, Options{Network: "open"})
	webDir := e.Dir
	_, api := secondVM(t, e, "open")
	apiDir := filepath.Join(filepath.Dir(webDir), "api")
	elsewhere := t.TempDir()
	link := filepath.Join(elsewhere, "to-web")
	if err := os.Symlink(webDir, link); err != nil {
		t.Fatal(err)
	}
	e.Dir = elsewhere
	fe := finder{e}
	for given, want := range map[string]vmname.VM{
		web.Name().String(): web.Name(),
		web.Alias:           web.Name(),
		"web":               web.Name(),
		"api":               api,
		webDir:              web.Name(),
		link:                web.Name(),
		"./to-web":          web.Name(),
		apiDir + "/":        api,
	} {
		if got, err := fe.resolve(given); err != nil || got != want {
			t.Errorf("resolve(%q) = %q, %v; want %q", given, got, msg.NamesOf(err), want)
		}
	}
	for _, given := range []string{"nope", "Web", "we", "devvm-web-00000000000000", "./web", filepath.Join(elsewhere, "web"), "devvm-img-0123456789ab"} {
		if got, err := fe.resolve(given); msg.IDOf(err) != "vm_unknown" {
			t.Errorf("resolve(%q) = %q, %v; want vm_unknown", given, got, msg.NamesOf(err))
		}
	}
	// A gone folder's path still names its VM.
	if err := os.Remove(apiDir); err != nil {
		t.Fatal(err)
	}
	if got, err := fe.resolve(apiDir); err != nil || got != api {
		t.Errorf("resolve of a gone folder's path = %q, %v; want %s", got, msg.NamesOf(err), api)
	}
	// Two folders named web: refused, each VM with its folder.
	other := otherWeb(t, e, filepath.Dir(webDir))
	_, err := fe.resolve("web")
	names := msg.NamesOf(err)
	for _, part := range []string{"vm_ambiguous name=web ", web.Name().String() + ` in "` + webDir + `"`, other.String() + ` in "` + filepath.Join(filepath.Dir(webDir), "other", "web") + `"`} {
		if !strings.Contains(names, part) {
			t.Errorf("resolve(web) with two = %v, without %q", names, part)
		}
	}
	if got, err := fe.resolve(web.Alias); err != nil || got != web.Name() {
		t.Errorf("resolve of the alias with two webs = %q, %v", got, msg.NamesOf(err))
	}
}

// devvm stop VM stops the VM it names from any folder, saying which it is
// when given anything but its full name, and checks its folder's .git
// after only when the folder is the VM's own and readable: a gone folder
// is warned of, a folder made again at its path is left alone, and a
// folder devvm can't read fails once the VM is stopped.
func TestStopNamed(t *testing.T) {
	e, f, _ := upEnv(t, allNative())
	web := existingVM(t, e, Options{Network: "open"}).Name()
	webDir := e.Dir
	e.Dir = t.TempDir()
	stopped := func(vm vmname.VM) bool { return f.Instances[vm].Status == backend.StatusStopped }
	restart := func() {
		t.Helper()
		in := f.Instances[web]
		in.Status = backend.StatusRunning
		f.Instances[web] = in
	}
	var infos, warns []string
	fake(e).OnInfo = func(m msg.M) { infos = append(infos, m.Names()) }
	fake(e).OnWarn = func(m msg.M) { warns = append(warns, m.Names()) }

	if err := (Stops{e}).StopVMs(t.Context(), []string{"devvm-web"}); err != nil || !stopped(web) {
		t.Fatalf("stop by alias: %v, stopped %v", msg.NamesOf(err), stopped(web))
	}
	if !slices.Contains(infos, "vm_named dir="+webDir+" name=devvm-web vm="+web.String()) {
		t.Errorf("by alias, said %q", infos)
	}

	// The folder made again at its path: stopped, its .git left alone,
	// which it warns of, as no .git of the VM's was checked.
	restart()
	if err := os.RemoveAll(webDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(webDir, 0o700); err != nil {
		t.Fatal(err)
	}
	warns = nil
	want := []string{"stop_git_other dir=" + webDir + " vm=" + web.String()}
	if err := (Stops{e}).StopVMs(t.Context(), []string{web.String()}); err != nil || !stopped(web) || !slices.Equal(warns, want) {
		t.Errorf("a folder made again: %v, stopped %v, warned %q", msg.NamesOf(err), stopped(web), warns)
	}

	// Its folder devvm can't read: stopped, then refused.
	restart()
	unreadable(t, webDir, func() {
		err := (Stops{e}).StopVMs(t.Context(), []string{web.String()})
		if msg.IDOf(err) != "stop_folder_unreadable" || !stopped(web) {
			t.Errorf("an unreadable folder: %v, stopped %v", msg.NamesOf(err), stopped(web))
		}
	})

	// Its folder gone: stopped, and the unchecked .git warned of.
	restart()
	if err := os.Remove(webDir); err != nil {
		t.Fatal(err)
	}
	warns = nil
	if err := (Stops{e}).StopVMs(t.Context(), []string{webDir}); err != nil || !stopped(web) {
		t.Errorf("a gone folder: %v, stopped %v", msg.NamesOf(err), stopped(web))
	}
	if !slices.Equal(warns, []string{"stop_git_unchecked dir=" + webDir + " vm=" + web.String()}) {
		t.Errorf("a gone folder warned %q", warns)
	}
}

// devvm stop VM... resolves every VM first, so one it can't name stops
// none; it stops each of the rest, saying each failure and counting
// them; devvm stop --all stops each VM that runs, and says when none
// does.
func TestStopMany(t *testing.T) {
	t.Parallel()
	e, f, _ := upEnv(t, allNative())
	web := existingVM(t, e, Options{Network: "open"}).Name()
	_, api := secondVM(t, e, "open")
	running := func(vm vmname.VM) bool { return f.Instances[vm].Status == backend.StatusRunning }
	if err := (Stops{e}).StopVMs(t.Context(), []string{"web", "nope"}); msg.NamesOf(err) != "vm_unknown name=nope" || !running(web) {
		t.Errorf("with one unknown: %v, web running %v", msg.NamesOf(err), running(web))
	}

	var warns []string
	fake(e).OnWarn = func(m msg.M) { warns = append(warns, msg.IDOf(m)) }
	f.Errs = map[string]error{"Stop": errors.New("boom")}
	if err := (Stops{e}).StopVMs(t.Context(), []string{"web", "api", web.String()}); msg.NamesOf(err) != "stop_some_failed count=2" {
		t.Errorf("both failing: %v", msg.NamesOf(err))
	}
	if !slices.Equal(warns, []string{"stop_named_failed", "stop_named_failed"}) {
		t.Errorf("both failing warned %q", warns)
	}
	// A failure that's a message is said as it is, never inside another.
	warns = nil
	f.Errs = map[string]error{"Stop": msg.VMLost(web)}
	if err := (Stops{e}).StopVMs(t.Context(), []string{"web", "api"}); msg.NamesOf(err) != "stop_some_failed count=2" {
		t.Errorf("both failing with a message: %v", msg.NamesOf(err))
	}
	if !slices.Equal(warns, []string{"vm_lost", "vm_lost"}) {
		t.Errorf("both failing with a message warned %q", warns)
	}
	f.Errs = nil

	// A backend that can't list its VMs: --all stops none, saying why.
	f.Errs = map[string]error{"List": errors.New("no list")}
	if err := (Stops{e}).StopAll(t.Context()); err == nil || !running(web) || !running(api) {
		t.Errorf("--all, a list failing: %v, web running %v, api running %v", msg.NamesOf(err), running(web), running(api))
	}
	f.Errs = nil

	// One still being made: --all says so and leaves it running.
	st, err := state.ReadVM(e.Dirs, api)
	if err != nil {
		t.Fatal(err)
	}
	created := st.Created
	change(t, st, func(st *state.VM) error { st.Created = time.Time{}; return nil })
	var notes []string
	fake(e).OnNote = func(m msg.M) { notes = append(notes, m.Names()) }
	if err := (Stops{e}).StopAll(t.Context()); err != nil || running(web) || !running(api) {
		t.Errorf("--all, one being made: %v, web running %v, api running %v", msg.NamesOf(err), running(web), running(api))
	}
	if !slices.Equal(notes, []string{"stop_all_unfinished vm=" + api.String()}) {
		t.Errorf("--all, one being made, noted %q", notes)
	}
	st, err = state.ReadVM(e.Dirs, api)
	if err != nil {
		t.Fatal(err)
	}
	change(t, st, func(st *state.VM) error { st.Created = created; return nil })
	in := f.Instances[web]
	in.Status = backend.StatusRunning
	f.Instances[web] = in

	if err := (Stops{e}).StopAll(t.Context()); err != nil || running(web) || running(api) {
		t.Errorf("--all: %v, web running %v, api running %v", msg.NamesOf(err), running(web), running(api))
	}
	var infos []string
	fake(e).OnInfo = func(m msg.M) { infos = append(infos, msg.IDOf(m)) }
	if err := (Stops{e}).StopAll(t.Context()); err != nil || !slices.Equal(infos, []string{"stop_none_running"}) {
		t.Errorf("--all with none running: %v, said %q", msg.NamesOf(err), infos)
	}
}

// devvm rm VM deletes a VM whose folder is there from another folder, as
// devvm rm in that folder does, asking with the VM and its folder named;
// one whose folder devvm can't read is refused before anything is asked,
// and one whose folder was made again gets devvm rm's question for that.
func TestRmVMFolderThere(t *testing.T) {
	e, f, _ := upEnv(t, allNative())
	web := existingVM(t, e, Options{Network: "open"}).Name()
	webDir := e.Dir
	lc := Lifecycle{e}
	e.Dir = t.TempDir()
	asked := answers(t, e, false)
	if err := lc.RmVM(t.Context(), "web", RmOptions{}); err != nil || !slices.Equal(*asked, []string{"rm_confirm dir=" + webDir + " vm=" + web.String()}) {
		t.Errorf("declined: %v, asked %q", msg.NamesOf(err), *asked)
	}
	if _, ok := f.Instances[web]; !ok {
		t.Fatal("deleted when declined")
	}
	unreadable(t, webDir, func() {
		*asked = nil
		err := lc.RmVM(t.Context(), web.String(), RmOptions{Force: true})
		if msg.IDOf(err) != "vm_folder_unreadable" || len(*asked) > 0 {
			t.Errorf("an unreadable folder: %v, asked %q", msg.NamesOf(err), *asked)
		}
		if _, ok := f.Instances[web]; !ok {
			t.Fatal("deleted though its folder can't be read")
		}
	})

	// Its folder made again: asked as devvm rm in that folder asks, which
	// --force doesn't answer, and nothing else; without a terminal its
	// refusal names devvm rm VM; yes deletes it.
	if err := os.RemoveAll(webDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(webDir, 0o700); err != nil {
		t.Fatal(err)
	}
	*asked = nil
	other := "delete_other_folder_vm vm=" + web.String() + " was=" + webDir
	if err := lc.RmVM(t.Context(), web.String(), RmOptions{Force: true}); err != nil || !slices.Equal(*asked, []string{other}) {
		t.Errorf("a folder made again, declined: %v, asked %q", msg.NamesOf(err), *asked)
	}
	if _, ok := f.Instances[web]; !ok {
		t.Fatal("deleted when declined")
	}
	fake(e).Terminal = false
	err := lc.RmVM(t.Context(), web.String(), RmOptions{Force: true})
	if want := "vm_other_folder_rm command=devvm rm " + web.String() + " vm=" + web.String() + " was=" + webDir; msg.NamesOf(err) != want {
		t.Errorf("a folder made again, no terminal: %v, want %s", msg.NamesOf(err), want)
	}
	if _, ok := f.Instances[web]; !ok {
		t.Fatal("deleted without a terminal")
	}
	answers(t, e, true)
	if err := lc.RmVM(t.Context(), webDir, RmOptions{Force: true}); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if _, ok := f.Instances[web]; ok {
		t.Error("not deleted on yes")
	}
}

// UseVM points a VM environment at the folder of the VM a command line
// names, its own VM's and never a parent's, so the commands that go
// through the folder act on that VM from any folder; a VM whose folder
// isn't there, or whose state names another VM's folder, is refused,
// and e is left as it was.
func TestUseVM(t *testing.T) {
	t.Parallel()
	e, f, _ := upEnv(t, allNative())
	web := existingVM(t, e, Options{Network: "open"}).Name()
	webDir := e.Dir
	_, api := secondVM(t, e, "open")
	elsewhere := t.TempDir()
	e.Dir = elsewhere
	var infos []string
	fake(e).OnInfo = func(m msg.M) { infos = append(infos, m.Names()) }
	if err := UseVM(t.Context(), e, "devvm restart", "web"); err != nil || e.Dir != webDir || e.Folder != FolderHere {
		t.Fatalf("UseVM(web) = %v, Dir %s, rule %v", msg.NamesOf(err), e.Dir, e.Folder)
	}
	if !slices.Contains(infos, "vm_named dir="+webDir+" name=web vm="+web.String()) {
		t.Errorf("said %q", infos)
	}
	if err := (Stops{e}).Stop(t.Context()); err != nil || f.Instances[web].Status != backend.StatusStopped {
		t.Errorf("stop of the VM used: %v", msg.NamesOf(err))
	}

	// api's folder gone: refused, e as it was.
	e.Dir, e.Folder = elsewhere, FolderAuto
	apiDir := filepath.Join(filepath.Dir(webDir), "api")
	if err := os.Remove(apiDir); err != nil {
		t.Fatal(err)
	}
	err := UseVM(t.Context(), e, "devvm restart", api.String())
	if msg.NamesOf(err) != "vm_folder_not_there command=devvm restart dir="+apiDir+" vm="+api.String() || e.Dir != elsewhere {
		t.Errorf("a gone folder: %v, Dir %s", msg.NamesOf(err), e.Dir)
	}

	// A state that names web's folder, which has a VM of its own.
	st, err := state.ReadVM(e.Dirs, api)
	if err != nil {
		t.Fatal(err)
	}
	if err := set(t, st, keyDir, webDir); err != nil {
		t.Fatal(err)
	}
	if err := UseVM(t.Context(), e, "devvm restart", api.String()); msg.NamesOf(err) != "vm_not_folders dir="+webDir+" vm="+api.String() || e.Dir != elsewhere {
		t.Errorf("another VM's folder: %v, Dir %s", msg.NamesOf(err), e.Dir)
	}
}

// devvm stop in a folder with no VM offers the VMs that run, starting on
// stopping none, so a choice of none keeps every VM running and says
// there's no VM here, as without the picker; where the picker can't show,
// it reads no backend at all.
func TestStopPick(t *testing.T) {
	e, f, _ := upEnv(t, allNative())
	web := existingVM(t, e, Options{Network: "open"}).Name()
	e.Dir = t.TempDir()
	var shown []PickRow
	choose := 0
	e.PickOne = func(_ msg.M, rows []PickRow) int { shown = rows; return choose }
	// Where the picker can't show: no backend read, no picker.
	var labels []string
	fake(e).OnStatus = func(m msg.M) { labels = append(labels, msg.IDOf(m)) }
	err := (Stops{e}).Stop(t.Context())
	if msg.IDOf(err) != "no_vm" || shown != nil || slices.Contains(labels, "reading_vms") {
		t.Errorf("no terminal: %v, rows %+v, status lines %q", msg.NamesOf(err), shown, labels)
	}
	fake(e).OnStatus = nil
	fake(e).Picks = true
	err = (Stops{e}).Stop(t.Context())
	if msg.IDOf(err) != "no_vm" || f.Instances[web].Status != backend.StatusRunning {
		t.Errorf("none chosen: %v", msg.NamesOf(err))
	}
	if len(shown) != 2 || !shown[0].On || shown[0].Name != pickNone || shown[1].Name != "devvm-web" || shown[1].On {
		t.Errorf("rows %+v, want none, on, then devvm-web", shown)
	}
	choose = 1
	if err := (Stops{e}).Stop(t.Context()); err != nil || f.Instances[web].Status != backend.StatusStopped {
		t.Errorf("web chosen: %v", msg.NamesOf(err))
	}
	// None runs: no picker.
	shown = nil
	if err := (Stops{e}).Stop(t.Context()); msg.IDOf(err) != "no_vm" || shown != nil {
		t.Errorf("none running: %v, rows %+v", msg.NamesOf(err), shown)
	}
	// --here asks for this folder's own VM alone: no picker.
	in := f.Instances[web]
	in.Status = backend.StatusRunning
	f.Instances[web] = in
	e.Folder, shown = FolderHere, nil
	if err := (Stops{e}).Stop(t.Context()); msg.IDOf(err) != "no_vm" || shown != nil {
		t.Errorf("--here: %v, rows %+v", msg.NamesOf(err), shown)
	}
	e.Folder = FolderAuto
	e.PickOne = nil
	if err := (Stops{e}).Stop(t.Context()); msg.IDOf(err) != "no_vm" {
		t.Errorf("no picker: %v", msg.NamesOf(err))
	}
}
