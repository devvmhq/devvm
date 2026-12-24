package vm

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/kernel"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/platform"
	"github.com/devvmhq/devvm/internal/project"
	"github.com/devvmhq/devvm/internal/sshagent"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/vmname"
)

// finder finds the VM a command acts on (target): the folder's own, the
// nearest parent folder's, or one named, and refuses one that isn't what
// the command needs. It's the one place a VM's state is read by its
// folder's hash and the parent folders are looked through, and it reads
// the folder devvm runs in only then (dir), so the commands that act on
// no VM's folder run from one that's gone.
type finder struct{ *Env }

// target is the VM the finder finds, and what a command does with that
// VM (target.go): it's read from its backend once, by the finder, and
// again after each start and stop.
type target struct {
	e      *Env // what it runs with
	f      project.Folder
	st     *state.VM       // its state; one that doesn't exist for a new VM
	b      backend.Backend // its backend: the one its state records, else a new VM's
	in     backend.Instance
	exists bool // the backend has it: in is its answer
	// other: it was made for an earlier folder at f.Dir, deleted and made
	// again since (sameFolder), or, unread, devvm can't read the folder
	// to tell, so it's taken for another folder's.
	other  bool
	unread error
	// moved: the finder moved it here, from the path its folder had
	// (finder.moveHere).
	moved bool
	// sub is the folder devvm runs in when the VM is a parent folder's
	// (f.Dir), and so mounts it at the same path; "" when it's this
	// folder's own.
	sub string
	// repo is, for a parent folder's VM, the nearest folder from sub up,
	// below f.Dir, with a .git of its own; "" when none has one.
	repo string
	// agent is the SSH agent socket devvm's connections to the VM carry
	// (Env.agentSocket): the one it runs with, which a start sets
	// (starter.bringUp); "" for none.
	agent string
	// kernel is the kernel a slim VM's start boots, which its launch
	// chose (kernels.move); zero for any other start.
	kernel kernel.Move
	// fresh: this command started the VM (starter.bringUp).
	fresh bool
	// cleared: what its clone's copy cut short left has been deleted
	// (seeder.clearCut).
	cleared bool
	// seedHeld: this command holds its copy lock (seeder.holdSeed).
	seedHeld bool
	// urls is what this command's copies may still resolve of the repos'
	// URLs (urlBudget); nil until the first.
	urls *urlBudget
	// undoing: a remake of it isn't done, so its undo runs as this command
	// ends, and its remake lock is held until then (remaking.hold).
	undoing bool
	// saveHeld: the command keeps the VM up across its starts to save
	// (ensureRunningToSave) and stops it itself (stopSaved), as devvm rm
	// does for its check and its export.
	saveHeld bool
	// savedBoot: a start to save (ensureRunningToSave) booted the VM, or
	// tried to, having found it stopped (starter.bringUp), so stopSaved
	// stops it again;
	// saveWarned: that start's warning (temp_folder_vm_save) was given.
	savedBoot, saveWarned bool
}

// need is what a command needs of the VM it acts on. The zero need is
// the folder's VM, which needn't exist, as e.Folder decides which it is.
type need struct {
	// own: the folder's own VM, never a parent folder's (devvm --clone,
	// devvm adopt).
	own bool
	// name: the project VM it names, by its name or its ssh alias, in the
	// folder its state records (devvm rm VM), and never the folder's.
	name string
	has  has
	// folder: one that has (exists, or its remake didn't finish) was made
	// for this folder (vm_other_folder). hasMade implies it.
	folder bool
	// noVM is the refusal of a VM that hasn't what has asks, by the
	// folder: msg.NoVM when nil.
	noVM func(dir string) msg.M
	// move is whether a VM whose folder moved here, found for a folder
	// without one, is moved here (moveHere): after asking, by default.
	move moves
}

// moves is how the finder moves a VM whose folder moved to the folder
// devvm runs in (moveHere).
type moves int

const (
	moveAsk   moves = iota // after asking, [y/N]; where it can't ask it refuses
	moveForce              // without asking (devvm adopt --force)
	moveNone               // never: the folder has no VM then
)

// has is how much of the VM a need asks to be there.
type has int

const (
	hasAny     has = iota // nothing: a new VM's name and backend, if none
	hasVM                 // its backend has it, or its remake didn't finish (its machine may be gone)
	hasMachine            // its backend has it
	// hasMade: as hasVM, made for this folder, its creation finished,
	// and no remake of it pending, which devvm finishes first.
	hasMade
)

// FolderRule is which VM a command on the folder's VM uses when a folder
// it's inside has one: --here and --parent, else the default.
type FolderRule int

const (
	// FolderAuto is the default: the folder's own VM when it has one,
	// else the nearest parent folder's, unless a repo of its own is in
	// between that isn't one of the parent's workspace clone's repos.
	FolderAuto FolderRule = iota
	// FolderHere is --here: the folder's own, never a parent's.
	FolderHere
	// FolderParent is --parent: the nearest parent folder's, across a
	// repo of its own and past the folder's own VM.
	FolderParent
)

// folderUse is what resolveFolder decides a folder uses.
type folderUse int

const (
	// useNone: neither its own VM nor a parent's, so up makes its own and
	// every other command says no_vm.
	useNone   folderUse = iota
	useOwn              // the folder's own VM, which it has
	useParent           // the nearest parent folder's VM
)

// target finds the VM a command acts on, as n says, and refuses one that
// hasn't what n asks. It looks under a status line, as it asks the
// backend and looks up folders' disks.
func (e finder) target(ctx context.Context, n need) (*target, error) {
	defer e.Status(msg.FindingVM())()
	var t *target
	var err error
	switch {
	case n.name != "":
		t, err = e.named(ctx, n.name)
	case n.own:
		t, err = e.own(ctx, n.move)
	default:
		t, err = e.folders(ctx, n.move)
	}
	if err != nil {
		return nil, err
	}
	return t, n.check(t)
}

// check refuses t when it hasn't what n asks, in this order: there (else
// noVM), its folder readable (vm_folder_unreadable) unless n names the
// VM, made for this folder, no remake pending, its creation finished.
func (n need) check(t *target) error {
	noVM := n.noVM
	if noVM == nil {
		noVM = msg.NoVM
	}
	pending := remakePending(t.st)
	there := t.exists || pending
	switch {
	case n.has == hasMachine && !t.exists, (n.has == hasVM || n.has == hasMade) && !there:
		return noVM(t.f.Dir)
	case n.name == "" && there && t.unread != nil:
		return folderUnreadable(t.f.Dir, t.f.Name, t.unread)
	case (n.folder || n.has == hasMade) && there && t.other:
		return msg.VMOtherFolder(t.f.Name, t.st.Dir)
	case n.has == hasMade && pending:
		return msg.RemakePending(t.f.Dir, t.f.Name)
	case n.has == hasMade:
		return refuseUnfinished(t.f.Name, t.st)
	}
	return nil
}

// refuseUnfinished refuses the VM vm, whose state is st, when its
// creation didn't finish (vm_unfinished): it would start without its
// network choice. The finder's refusal for a command that needs the VM
// made, and every start's (starter.bringUp); a VM found otherwise (a
// link's target, a remake, a state read again) is refused with it too.
func refuseUnfinished(vm vmname.VM, st *state.VM) error {
	if !st.Finished() {
		return msg.VMUnfinished(vm)
	}
	return nil
}

// dir is the folder devvm runs in, a physical path (e.Dir), read the
// first time it's needed.
func (e finder) dir() (string, error) {
	if e.Dir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		if e.Dir, err = filepath.EvalSymlinks(wd); err != nil {
			return "", err
		}
	}
	return e.Dir, nil
}

// folders finds the folder's VM, which needn't exist, with the backend
// that has it or would make it: the folder's own (own) or the nearest
// parent folder's, as resolveFolder decides under e.Folder, a parent's
// said in an info line first. A VM whose folder moved here is its own,
// once moved as mv says.
func (e finder) folders(ctx context.Context, mv moves) (*target, error) {
	t, err := e.own(ctx, mv)
	if err != nil {
		return nil, err
	}
	// A folder with state of its own has a VM, even one its backend has
	// lost: never a parent's in its place, unless --parent.
	use, p, err := resolveFolder(t.f.Dir, t.exists || t.st.Exists(), e.Folder, func() (*target, error) { return e.parentVM(ctx) })
	if err != nil {
		return nil, err
	}
	if use == useParent {
		e.Info(msg.UsingParentVM(p.f.Dir, p.f.Name))
		return p, nil
	}
	return t, nil
}

// resolveFolder decides which VM the folder dir uses under rule: own when
// the folder has its own (its state, or its backend has it), else the VM
// of the nearest parent folder with one, which parent finds (parentVM:
// nil for none, with the repo of its own in between, if any), asked only
// when the rule needs it. With FolderAuto the folder's own wins, and a
// parent's is passed over below a repo of its own; FolderHere never asks
// for a parent's; FolderParent takes the parent's whatever the folder
// has, and refuses a folder that's inside none with a VM
// (no_parent_vm).
func resolveFolder(dir string, own bool, rule FolderRule, parent func() (*target, error)) (folderUse, *target, error) {
	ownUse := useNone
	if own {
		ownUse = useOwn
	}
	if rule == FolderHere || rule == FolderAuto && own {
		return ownUse, nil, nil
	}
	p, err := parent()
	switch {
	case err != nil:
		return useNone, nil, err
	case p == nil && rule == FolderParent:
		return useNone, nil, msg.NoParentVM(dir)
	case p == nil || rule == FolderAuto && p.repo != "":
		return ownUse, nil, nil
	}
	return useParent, p, nil
}

// own finds the folder's own VM, which needn't exist, never a parent
// folder's: the VM whose state records the folder (state), else one
// whose folder moved here, moved here as mv says (moveHere). One that
// exists has the name and the backend its state records, whichever
// backend is asked now. Only a new VM gets a name, fitting its backend's.
func (e finder) own(ctx context.Context, mv moves) (*target, error) {
	dir, err := e.dir()
	if err != nil {
		return nil, err
	}
	var rec recorded
	f, st, err := e.state(dir, &rec)
	if err != nil {
		return nil, err
	}
	moved := false
	if !st.Exists() && mv != moveNone {
		if f, st, err = e.moveHere(ctx, dir, mv, &rec); err != nil {
			return nil, err
		}
		moved = st.Exists()
	}
	if !st.Exists() {
		if f, st, err = e.newName(dir); err != nil {
			return nil, err
		}
	}
	t, err := e.inspect(ctx, f, st)
	if t != nil {
		t.moved = moved
	}
	return t, err
}

// again finds t, the folder's own VM, found before (own), again when its
// state changed since: another devvm made it, finished making it, moved
// it here or deleted it meanwhile. One whose state is as it was is t, as
// it was; one found again is refused as up's target is
// (vm_other_folder). It never moves a VM here itself.
func (e finder) again(ctx context.Context, t *target) (*target, error) {
	_, st, err := e.state(t.f.Dir, new(recorded))
	if err != nil {
		return nil, err
	}
	if !st.Exists() {
		// A new VM's state, as own found it.
		if st, err = state.ReadVM(e.Dirs, t.f.Name); err != nil {
			return nil, err
		}
	}
	if sameCreation(st, t.st) {
		return t, nil
	}
	n, err := e.own(ctx, moveNone)
	if err != nil {
		return nil, err
	}
	return n, need{folder: true}.check(n)
}

// state reads the state of dir's VM and returns the folder with the name
// it records ("" for none): the state in the VM folder its path's hash
// names (project.Hash), when it records dir, else the state that records
// dir (rec: a VM whose folder moved here, or a new VM's whose first name
// another VM's folder moved away with). A VM whose folder moved away from
// dir is no VM of dir's.
func (e finder) state(dir string, rec *recorded) (project.Folder, *state.VM, error) {
	if _, err := project.New(dir, 0); err != nil {
		if bad, ok := errors.AsType[*project.BadPathError](err); ok {
			return project.Folder{}, nil, msg.BadPath(bad.Dir)
		}
		return project.Folder{}, nil, err
	}
	st, err := state.ReadHash(e.Dirs, project.Hash(dir))
	if err == nil && (!st.Exists() || st.Dir != dir) {
		var at *state.VM
		if at, err = rec.at(e.Dirs, dir); at != nil {
			st = at
		} else if err == nil && st.Exists() {
			st = new(state.VM)
		}
	}
	if err == nil {
		err = checkState(st)
	}
	if err != nil {
		return project.Folder{}, nil, err
	}
	return project.Folder{Dir: dir, Name: st.Name()}, st, nil
}

// maxNames is how many names (project.Nth) newName tries for a folder.
const maxNames = 100

// newName is the name a new VM for dir gets, with its state, which
// doesn't exist: fitting the names of the backend it would be made on,
// and the first whose VM folder holds no state (project.Nth), as a VM
// whose folder moved away from dir keeps its own.
func (e finder) newName(dir string) (project.Folder, *state.VM, error) {
	first, err := e.Registry.For(new(state.VM))
	if err != nil {
		return project.Folder{}, nil, err
	}
	nameMax := first.Backend.NameMax()
	for n := range maxNames {
		f, err := project.Nth(dir, nameMax, n)
		if errors.Is(err, project.ErrNoRoom) {
			return project.Folder{}, nil, msg.VMNameNoRoom(first.Backend.Name(), strconv.Itoa(nameMax))
		} else if err != nil {
			return project.Folder{}, nil, err
		}
		h, _ := f.Name.Hash()
		if held, err := state.ReadHash(e.Dirs, h); err != nil || held.Exists() {
			continue // another folder's VM, or a state that can't be read
		}
		st, err := state.ReadVM(e.Dirs, f.Name)
		return f, st, err
	}
	return project.Folder{}, nil, fmt.Errorf("no free VM name for %s", dir)
}

// parentVM finds the VM of the nearest parent folder with state of its own
// (project.Parents, stopping before home and the root, and at a folder
// that is or holds a temporary folder, whose VM no start opens) for
// resolveFolder, else nil, with the nearest folder below it with a .git of
// its own (repo), the folder devvm runs in included, but none when that's
// one of a workspace clone's repos (coversRepo). Only folders without
// state are passed over: the search stops at the first with state, which
// gives nil unless its backend has its VM and it was made for that folder.
// A VM in an outer folder can replace a nested folder through its mount,
// and devvm then never skips the nested folder's VM for the outer one's.
func (e finder) parentVM(ctx context.Context) (*target, error) {
	here, err := e.dir()
	if err != nil {
		return nil, err
	}
	repo := ""
	if hasGit(here) {
		repo = here
	}
	var found *project.Folder
	var fst *state.VM
	u := unsafeOf(e.Dirs)
	err = e.parents(here, func(pf project.Folder, pst *state.VM) (bool, error) {
		// A folder that is or holds a temporary folder is no project
		// folder, and so are those above it, which hold it too. Its VM
		// isn't started (starter.refuseTempVM), so it's passed over, and
		// said so, unless it's a --clone VM whose clone is made.
		if tempOf(u, pf.Dir, pst) != "" {
			if pst.Exists() {
				e.Info(msg.TempParentVM(pf.Dir, pf.Name))
			}
			return false, nil
		}
		if !pst.Exists() {
			if repo == "" && hasGit(pf.Dir) {
				repo = pf.Dir
			}
			return true, nil
		}
		found, fst = &pf, pst
		return false, nil
	})
	if err != nil || found == nil || fst == nil {
		return nil, err
	}
	if same, err := e.sameFolder(ctx, *found, fst); err != nil {
		return nil, folderUnreadable(found.Dir, found.Name, err)
	} else if !same {
		return nil, nil
	}
	p, err := e.inspect(ctx, *found, fst)
	if err != nil || !p.exists {
		return nil, err
	}
	p.sub, p.repo = here, repo
	// A workspace clone has the repo, at the same path, and mounts
	// nothing: its folders are the VM's as its own folder's are.
	if repo != "" && coversRepo(fst, found.Dir, repo) {
		p.repo = ""
	}
	return p, nil
}

// parents calls each with the folders dir is inside whose VM a command
// in dir may use (project.Parents), nearest first, but those no VM can be
// made for, and with each one's state, which needn't exist, until each
// returns false or an error, which it returns.
func (e finder) parents(dir string, each func(project.Folder, *state.VM) (bool, error)) error {
	var rec recorded
	for _, p := range project.Parents(dir, e.Dirs.Home) {
		if _, err := project.New(p, 0); err != nil {
			continue // a folder no VM can be made for
		}
		pf, pst, err := e.state(p, &rec)
		if err != nil {
			return err
		}
		if more, err := each(pf, pst); err != nil || !more {
			return err
		}
	}
	return nil
}

// mountedBy is the VM of the nearest folder dir is inside that mounts
// that folder, and so dir, read-write: one whose state records the
// folder and that was made for it, running or not, as it can write there
// whenever it runs. A --clone VM mounts nothing, so it's passed over, and
// so is a state that can't be read. "" for none.
func (e finder) mountedBy(dir string) vmname.VM {
	var vm vmname.VM
	_ = e.parents(dir, func(pf project.Folder, pst *state.VM) (bool, error) {
		if pst.Exists() && !isClone(pst) && madeFor(pf, pst) {
			vm = pf.Name
			return false, nil
		}
		return true, nil
	})
	return vm
}

// mountsRepo is the VM, other than self, that mounts the folder dir, a
// workspace clone's repo, read-write: dir's own VM, or the VM of a folder
// dir is inside, nearest first, made for that folder and not a --clone VM,
// running or not; "" for none. Code in it can swap the repo's folder, or
// what's in it, under host git, so a workspace clone leaves such a repo
// alone. self is the VM the workspace clone is for, which may still mount
// the folder while devvm clone on makes it again.
func (e finder) mountsRepo(dir string, self vmname.VM) vmname.VM {
	mounts := func(f project.Folder, st *state.VM) bool {
		return st.Exists() && !isClone(st) && madeFor(f, st) && f.Name != self
	}
	if f, st, err := e.state(dir, new(recorded)); err == nil && mounts(f, st) {
		return f.Name
	}
	var vm vmname.VM
	_ = e.parents(dir, func(pf project.Folder, pst *state.VM) (bool, error) {
		if mounts(pf, pst) {
			vm = pf.Name
			return false, nil
		}
		return true, nil
	})
	return vm
}

// warnMounted warns, once a launch has found t, when another VM mounts
// the folder t's VM mounts (mountedBy): code in that VM can change the
// project's files and replace its folder (folderChanged). A --clone VM
// (clone: a new one) mounts nothing, so it gets no warning.
func (e finder) warnMounted(t *target, clone bool) {
	if clone || t.st.Exists() && isClone(t.st) {
		return
	}
	if vm := e.mountedBy(t.f.Dir); vm != "" {
		e.Warn(msg.ProjectInVMFolder(t.f.Dir, vm))
	}
}

// resolve returns the project VM that given names, as a command's VM or
// a link's TARGET gives it: a folder's path, with a / or starting with a
// dot (project.IsPath), relative to the folder devvm runs in, whose
// folder needn't be there any more; otherwise a VM's name or ssh alias,
// or its folder's name, byte for byte (project.Match). Every form is
// matched at once, so given names a VM only when no form names another,
// and a given that names more than one is refused with each VM and its
// folder (vm_ambiguous): no near miss and no form shadowing another
// picks a VM. It's the one reader of what a VM given on a command line
// names; named finds a VM by the name it returns.
func (e finder) resolve(given string) (vmname.VM, error) {
	inv, err := ReadStates(e.Dirs)
	if err != nil {
		return "", err
	}
	all := inv.Recorded()
	var vms []vmname.VM
	if project.IsPath(given) {
		dir := given
		if !filepath.IsAbs(dir) {
			here, err := e.dir()
			if err != nil {
				return "", err
			}
			dir = filepath.Join(here, dir)
		}
		vms = project.ForDir(physical(dir), all)
	} else {
		vms = project.Match(given, all)
	}
	switch len(vms) {
	case 0:
		return "", msg.VMUnknown(given)
	case 1:
		return vms[0], nil
	}
	shown := make([]string, len(vms))
	for i, vm := range vms {
		dir := "-"
		for _, r := range all {
			if r.Name == vm && r.Dir != "" {
				dir = r.Dir
			}
		}
		shown[i] = vm.String() + " in " + strconv.Quote(dir) // quoted, so a folder's name can't read as more of the list
	}
	return "", msg.VMAmbiguous(given, strings.Join(shown, ", "))
}

// namedTarget finds the VM that name gives on a command line (resolve)
// as n asks, and says which VM and folder that is when name isn't the
// VM's full name (vm_named), so a VM given by its alias, its folder's
// name or a path is shown before anything is done to it.
func (e finder) namedTarget(ctx context.Context, name string, n need) (*target, error) {
	vm, err := e.resolve(name)
	if err != nil {
		return nil, err
	}
	return e.targetGiven(ctx, vm, name, n)
}

// targetGiven finds vm, which resolve found for name, as n asks, by vm's
// own name, so it's that VM whatever another devvm changed since, and
// says which VM and folder name is when it isn't vm's full name
// (vm_named). A VM whose state went since resolve read it names nothing
// now, as name names nothing (vm_unknown).
func (e finder) targetGiven(ctx context.Context, vm vmname.VM, name string, n need) (*target, error) {
	n.name = vm.String()
	t, err := e.target(ctx, n)
	if msg.IDOf(err) == "adopt_unknown_vm" {
		return nil, msg.VMUnknown(name)
	}
	if err != nil {
		return nil, err
	}
	if name != vm.String() {
		e.Info(msg.VMNamed(t.st.Dir, name, vm))
	}
	return t, nil
}

// UseVM makes e act on the VM that name gives (finder.resolve), from any
// folder, as a command run in that VM's folder does: devvm restart VM
// and the other commands that start or open a VM through its folder find
// it there, its own and never a parent folder's (FolderHere), with every
// check the folder's lookup makes, so a folder made again at its path
// (vm_other_folder) or one devvm can't read (vm_folder_unreadable) is
// refused as it is there. A VM whose folder isn't there can't be opened
// from it (vm_folder_not_there), and one whose state names a folder with
// a VM of its own isn't that folder's (vm_not_folders). command is the
// command given the VM, as devvm restart, for the refusal. It says which
// VM name is first, when name isn't its full name (vm_named).
func UseVM(ctx context.Context, e *Env, command, name string) error {
	f := e.finder
	vm, err := f.resolve(name)
	if err != nil {
		return err
	}
	st, err := state.ReadVM(e.Dirs, vm)
	if err != nil {
		return err
	}
	if name != vm.String() {
		e.Info(msg.VMNamed(st.Dir, name, vm))
	}
	defer e.Status(msg.CheckingVM(vm))()
	if e.FolderOf(ctx, st) != FolderThere {
		return msg.VMFolderNotThere(command, st.Dir, vm)
	}
	own, err := f.folderVM(st.Dir)
	switch {
	case err != nil:
		return err
	case own != vm:
		return msg.VMNotFolders(st.Dir, vm)
	}
	e.Dir, e.Folder = st.Dir, FolderHere
	return nil
}

// physical is dir, an absolute path, as a physical path, as a VM's state
// records its folder (pwd -P): its links resolved, and for a path that
// isn't there any more, as a gone folder's, those of the nearest folder
// above it that is, the rest joined on as given, so /tmp/gone is
// /private/tmp/gone on macOS.
func physical(dir string) string {
	dir = filepath.Clean(dir)
	rest := ""
	for p := dir; ; p = filepath.Dir(p) {
		if resolved, err := filepath.EvalSymlinks(p); err == nil {
			return filepath.Join(resolved, rest)
		}
		if p == filepath.Dir(p) {
			return dir
		}
		rest = filepath.Join(filepath.Base(p), rest)
	}
}

// named finds the project VM name names, by its name or its ssh alias,
// in the folder its state records, which may be another path than the
// one its name was made for, once its folder moved. Whether it is that
// folder's VM is sameFolder's: its path and the folder itself. A command
// whose VM may be given any way resolves it first (resolve), and passes
// the name it returns; devvm adopt VM takes only a name or an alias.
func (e finder) named(ctx context.Context, name string) (*target, error) {
	inv, err := ReadStates(e.Dirs)
	if err != nil {
		return nil, err
	}
	vm := project.Named(name, inv.Recorded())
	if vm == "" {
		return nil, msg.AdoptUnknownVM(name)
	}
	st, err := state.ReadVM(e.Dirs, vm)
	if err != nil {
		return nil, err
	}
	return e.inspect(ctx, project.Folder{Dir: st.Dir, Name: vm}, st)
}

// folderVM is the name of the VM the folder dir has of its own (state),
// "" for none: devvm rm VM checks it's the VM it names before it acts
// on the folder's.
func (e finder) folderVM(dir string) (vmname.VM, error) {
	_, st, err := e.state(dir, new(recorded))
	if err != nil {
		return "", err
	}
	return st.Name(), nil
}

// hasGit reports whether dir has a .git of its own: a repo, or a
// worktree's or submodule's .git file.
func hasGit(dir string) bool {
	_, err := os.Lstat(filepath.Join(dir, ".git"))
	return err == nil
}

// inspect finds the VM for folder f, whose state is st, on the backend
// its state records, else a new VM's, and reads it from its backend
// (target.refresh). One that exists gets its SSH agent (target.agent):
// a running VM's proxy's relay for a relayed start, the agent an older
// devvm's recorded start forwards, or none for a start devvm didn't
// record (sshagent.ReachOf); a stopped VM's, its choice.
func (e finder) inspect(ctx context.Context, f project.Folder, st *state.VM) (*target, error) {
	choice, err := e.Registry.For(st)
	if err != nil {
		return nil, err
	}
	b := choice.Backend
	if err := backend.Check(ctx, b); err != nil {
		return nil, err
	}
	t := e.newTarget(f, st, b)
	same, err := e.sameFolder(ctx, f, st)
	t.other, t.unread = !same, err
	if err := t.refresh(ctx); err != nil {
		return nil, err
	}
	if !t.exists {
		return t, nil
	}
	mode := sshagent.Mode(st)
	if t.in.Status == backend.StatusRunning {
		run, err := b.Running(ctx, st.Name())
		if err != nil {
			return nil, err
		}
		// A relayed start's VM gets its relay; only an older devvm's
		// recorded start gets the agent's own socket; one devvm didn't
		// record gets none.
		switch sshagent.ReachOf(st, run.ID) {
		case sshagent.Relay:
			t.agent = e.Dirs.AgentRelay(st.Name())
		case sshagent.Raw:
			t.agent = e.agentSocket(sshagent.Running(st, run.ID))
		case sshagent.None:
		}
		return t, nil
	}
	t.agent = e.agentSocket(mode)
	return t, nil
}

// folderUnreadable is vm_folder_unreadable for the folder dir of the VM
// vm, which err says devvm can't open or read, with its why
// (unreadableWhy).
func folderUnreadable(dir string, vm vmname.VM, err error) error {
	return msg.VMFolderUnreadable(dir, vm, unreadableWhy(dir, err)).Because(err)
}

// unreadableWhy is why err says devvm can't read the folder dir, for a
// message that names dir already: err's reason alone when err is about
// dir itself, as an open's is.
func unreadableWhy(dir string, err error) string {
	if pe, ok := errors.AsType[*fs.PathError](err); ok && filepath.Clean(pe.Path) == filepath.Clean(dir) {
		return pe.Err.Error()
	}
	return err.Error()
}

// sameFolder reports whether the VM was made for this folder (madeFor),
// on the volume the state records (Env.keepsVolume), so a clone of the
// disk mounted at the folder's own path isn't taken for it. The folder is
// opened once. A folder that can't be opened isn't taken for the VM's,
// and the error says why (vm_folder_unreadable).
func (e finder) sameFolder(ctx context.Context, f project.Folder, st *state.VM) (bool, error) {
	if !st.Exists() {
		return true, nil
	}
	s, ok, err := madeForOpen(f, st)
	if err != nil {
		return false, err
	}
	return ok && e.keepsVolume(ctx, st, s), nil
}

// madeFor reports whether the VM was made for this folder: its path, and
// the folder itself (platform.SameOpenFolder), on whichever device a boot
// numbered its disk. A VM without state has no folder to differ. It looks
// up no volume, so it takes a folder that sameFolder wouldn't for a VM's,
// which errs on the safe side for the warnings and the workspace clones
// that ask which VM mounts a folder.
func madeFor(f project.Folder, st *state.VM) bool {
	if !st.Exists() {
		return true
	}
	if _, ok, err := madeForOpen(f, st); err == nil {
		return ok
	}
	// A folder that can't be opened, as one whose read permission code in
	// a VM that mounts it took away, is judged by its stat, which needs
	// only search permission, so no VM hides from the checks that ask
	// which VM mounts a folder.
	id, err := platform.FolderID(f.Dir)
	return err == nil && st.Dir == f.Dir && platform.SameFolder(st.Dir, st.Folder(), f.Dir, id)
}

// madeForOpen is madeFor for a VM with state, with the folder as it read
// it once, opened with no link on its path (platform.StatFolder), and the
// error when it can't be read so.
func madeForOpen(f project.Folder, st *state.VM) (platform.FolderStat, bool, error) {
	s, err := platform.StatFolder(f.Dir)
	return s, err == nil && st.Dir == f.Dir && platform.SameOpenFolder(st.Dir, st.Folder(), f.Dir, s), err
}
