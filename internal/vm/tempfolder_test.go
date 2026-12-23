package vm

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/backend/backendtest"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/vmname"
)

// tempInProject makes e's TMPDIR a folder inside its project folder, so
// the project folder holds a temporary folder.
func tempInProject(e *Env) { e.Dirs.Temp = filepath.Join(e.Dir, "t") }

// startCalls counts the backend's Start calls since its first n calls.
func startCalls(f *backendtest.Fake, n int) int {
	c := 0
	for _, call := range f.Calls()[n:] {
		if call.Method == "Start" {
			c++
		}
	}
	return c
}

// A --clone VM whose clone is made mounts nothing of a folder that holds
// a temporary folder, so it opens and a remake that keeps it a clone goes
// ahead; one whose clone isn't made yet would copy from the folder, so its
// launch and its remake are refused, before anything starts.
func TestTempFolderClone(t *testing.T) {
	t.Parallel()
	e, f, _ := cloneEnv(t)
	st := existingVM(t, e, Options{Clone: true, Network: "open"})
	tempInProject(e)
	if err := (Launch{e}).Up(t.Context(), Options{}); err != nil {
		t.Fatalf("a made clone's launch: %v", msg.NamesOf(err))
	}
	tg, err := e.finder.target(t.Context(), need{has: hasMade})
	if err != nil {
		t.Fatal(err)
	}
	if err := (remaking{e}).refuseTemp(tg, remakeInVM{}); err != nil {
		t.Errorf("a made clone's remake: %v", msg.NamesOf(err))
	}
	if err := (remaking{e}).refuseTemp(tg, remakeInVM{Clone: CloneOff}); msg.IDOf(err) != "temp_folder_vm" {
		t.Errorf("devvm clone off: %v, want temp_folder_vm", msg.NamesOf(err))
	}
	if err := update(t.Context(), st, cloneSection, func(c *cloneInVM) error { c.Made.Seeded = false; return nil }); err != nil {
		t.Fatal(err)
	}
	if err := tg.stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	if tg, err = e.finder.target(t.Context(), need{has: hasMade}); err != nil {
		t.Fatal(err)
	}
	if err := (remaking{e}).refuseTemp(tg, remakeInVM{}); msg.IDOf(err) != "temp_folder_vm" {
		t.Errorf("an unmade clone's remake: %v, want temp_folder_vm", msg.NamesOf(err))
	}
	n := len(f.Calls())
	if err := (Launch{e}).Up(t.Context(), Options{}); msg.IDOf(err) != "temp_folder_vm" {
		t.Errorf("an unmade clone's launch: %v, want temp_folder_vm", msg.NamesOf(err))
	}
	if c := startCalls(f, n); c != 0 {
		t.Errorf("an unmade clone's refused launch started it %d times", c)
	}
}

// A VM that a start to save booted (savedBoot), its folder holding a
// temporary folder, is stopped again (stopSaved), but not one that start
// didn't boot nor one whose folder holds none; a stop that fails is
// warned of, as the VM may still run.
func TestStopSaved(t *testing.T) {
	e, f, _ := upEnv(t, allNative())
	vm := existingVM(t, e, Options{Network: "open"}).Name()
	tg, err := e.finder.target(t.Context(), need{has: hasMade})
	if err != nil {
		t.Fatal(err)
	}
	status := func() backend.Status { return f.Instances[vm].Status }
	tg.savedBoot = true
	tg.stopSaved(t.Context())
	if status() != backend.StatusRunning {
		t.Fatal("a VM of a folder that holds no temporary folder was stopped")
	}
	tempInProject(e)
	tg.savedBoot = false
	tg.stopSaved(t.Context())
	if status() != backend.StatusRunning {
		t.Fatal("a VM that no start to save booted was stopped")
	}
	var warned []string
	fake(e).OnWarn = func(m msg.M) { warned = append(warned, m.ID()) }
	f.Errs = map[string]error{"Stop": errors.New("no")}
	tg.savedBoot = true
	tg.stopSaved(t.Context())
	if status() != backend.StatusRunning || len(warned) != 1 || warned[0] != "temp_folder_vm_up" {
		t.Fatalf("a failed stop: %s, warned %q, want temp_folder_vm_up", status(), warned)
	}
	f.Errs = nil
	tg.savedBoot = true
	tg.stopSaved(t.Context())
	if status() != backend.StatusStopped {
		t.Error("a VM started only to save its work kept running")
	}
}

// A start to save a VM that was running already leaves it running.
func TestSaveStartLeavesRunning(t *testing.T) {
	e, f, _ := upEnv(t, allNative())
	vm := existingVM(t, e, Options{Network: "open"}).Name()
	tg, err := e.finder.target(t.Context(), need{has: hasMade})
	if err != nil {
		t.Fatal(err)
	}
	tempInProject(e)
	done, err := tg.ensureRunningToSave(t.Context())
	if err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	done()
	if f.Instances[vm].Status != backend.StatusRunning {
		t.Error("a start to save stopped a VM that was running")
	}
}

// A start to save a stopped VM's work, its folder holding a temporary
// folder, warns, and its done stops the VM again; a start that fails once
// the VM booted stops it at once.
func TestSaveStartStopsAgain(t *testing.T) {
	t.Parallel()
	e, f, _ := upEnv(t, allNative())
	vm := existingVM(t, e, Options{Network: "open"}).Name()
	tg, err := e.finder.target(t.Context(), need{has: hasMade})
	if err != nil {
		t.Fatal(err)
	}
	if err := tg.stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	tempInProject(e)
	var warned []string
	fake(e).OnWarn = func(m msg.M) { warned = append(warned, m.ID()) }
	done, err := tg.ensureRunningToSave(t.Context())
	if err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if f.Instances[vm].Status != backend.StatusRunning || len(warned) == 0 || warned[0] != "temp_folder_vm_save" {
		t.Fatalf("a start to save: %s, warned %q, want it running and temp_folder_vm_save", f.Instances[vm].Status, warned)
	}
	done()
	if f.Instances[vm].Status != backend.StatusStopped {
		t.Fatal("a start to save left the VM running")
	}
	// A second one on the same target, as a command that saves twice.
	if done, err = tg.ensureRunningToSave(t.Context()); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if f.Instances[vm].Status != backend.StatusRunning {
		t.Fatal("a second start to save didn't start the VM")
	}
	done()
	if f.Instances[vm].Status != backend.StatusStopped {
		t.Fatal("a second start to save left the VM running")
	}
	// Start boots it, then fails, as a start cut short after the boot.
	f.StartErr = func(v vmname.VM, _ backend.Want) error {
		in := f.Instances[v]
		in.Status = backend.StatusRunning
		f.Instances[v] = in // Start holds the fake's lock
		return errors.New("booted, then failed")
	}
	if _, err := tg.ensureRunningToSave(t.Context()); err == nil {
		t.Fatal("a start that failed went through")
	}
	if f.Instances[vm].Status != backend.StatusStopped {
		t.Error("a start to save that failed left the VM running")
	}
}
