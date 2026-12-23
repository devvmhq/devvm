package safefile

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// ErrFenced is a Fenced's error for a path that a VM wrote, a link's target in the fenced
// folder or a path the caller says is the VM's, that leads out of the folder: devvm never looks
// it up, as a lookup of a path on an automount or a network volume can wait for good, and no
// time limit interrupts it.
var ErrFenced = errors.New("a path a VM wrote leads out of its folder")

// fenceLinks is the most links a Fenced follows for one path, as Linux's MAXSYMLINKS; PathMax
// the longest path it takes, or resolves to, as Linux's PATH_MAX, past which the system refuses
// one too (ENAMETOOLONG); fenceSteps the most names its lookups walk for one path, a lookup in
// the folder walking one name from the descriptor of the folder it's in, and every name of that
// folder's path when it opens it again from the fenced folder's, after a .. (fenceWalk); and
// fenceBudget the most they walk for all the paths it resolves, for one lookup of a caller's,
// such as one VM's git identity or one scan of a repo's submodules, past which every Resolve
// fails (ErrFenceBudget). So the paths a VM writes
// cost a bounded time, however their .. and their names are laid out, and however many a file
// of the VM's names.
const (
	fenceLinks  = 40
	PathMax     = 4096
	fenceSteps  = 1 << 15
	fenceBudget = 1 << 17
)

// ErrFenceBudget is Resolve's error once a Fenced's lookups have walked fenceBudget names.
var ErrFenceBudget = errors.New("past the lookups devvm makes for one caller")

// ErrInside is a Fenced's error for a path of yours that leads into the fenced folder, where a
// VM writes what's there: ReadYours's for a file there, and Resolve's for a path that reaches
// the folder by a name of its own, such as another case of its name on a volume that ignores
// case, or the folder's firmlink on macOS, which a look at its text alone wouldn't tell.
var ErrInside = errors.New("a path of yours leads into a folder a VM can write")

// Fenced is a folder a VM can write, a project folder, by its physical path and its descriptor
// (Root): what's in it is looked up from that descriptor alone, one name at a time, and a path
// a VM wrote, a link in the folder or a path its caller takes from a file there, is followed
// only while its text stays in the folder, never looked up once it leads out (ErrFenced). Any
// other path is looked up as the system would, each link on it followed, so a path of yours,
// such as an include of your git config, reaches what it names, but once it leads into the
// folder it's the folder's. Its zero value fences nothing; one whose folder couldn't be opened
// fences it all the same, and every lookup in it fails.
type Fenced struct {
	dir  string
	root *Root
	// info is the folder's own, as its descriptor has it, so a path that
	// reaches the folder by a name of its own is known as the folder
	// (ErrInside).
	info fs.FileInfo
	// Trace, when a test sets it, is called with each path looked up
	// outside the folder, before the look, and the call that looks.
	Trace func(op, path string)
	// spent is how many names Resolve's lookups have walked, of
	// fenceBudget.
	spent int
}

// Spent reports whether the fence's lookups have walked fenceBudget names, so every Resolve
// fails (ErrFenceBudget).
func (f *Fenced) Spent() bool { return f != nil && f.spent > fenceBudget }

// outside is the call op on p, a path outside the folder, about to be
// looked up (Trace).
func (f *Fenced) outside(op, p string) {
	if f != nil && f.Trace != nil {
		f.Trace(op, p)
	}
}

// OpenFenced fences the folder dir, an absolute path with no link on it, as a project folder's
// is. Its caller closes it.
func OpenFenced(dir string) *Fenced {
	f := &Fenced{dir: filepath.Clean(dir)}
	if r, err := OpenRoot(f.dir); err == nil {
		f.root = r
		if fi, err := r.Stat(); err == nil {
			f.info = fi
		}
	}
	return f
}

// isFolder reports whether fi, of a path outside the folder by its text, is the fenced folder
// itself, reached by a name of its own.
func (f *Fenced) isFolder(fi fs.FileInfo) bool {
	return f != nil && f.info != nil && fi.IsDir() && os.SameFile(fi, f.info)
}

// Close closes the folder's descriptor.
func (f *Fenced) Close() error {
	if f == nil || f.root == nil {
		return nil
	}
	return f.root.Close()
}

// Dir is the fenced folder's path, "" for none.
func (f *Fenced) Dir() string {
	if f == nil {
		return ""
	}
	return f.dir
}

// Inside is p, an absolute clean path, relative to the fenced folder, "." for the folder
// itself, and whether p is in it.
func (f *Fenced) Inside(p string) (string, bool) {
	if f == nil || f.dir == "" {
		return "", false
	}
	if p == f.dir {
		return ".", true
	}
	rel, ok := strings.CutPrefix(p, f.dir+string(filepath.Separator))
	return rel, ok && f.dir != string(filepath.Separator)
}

// above reports whether p, an absolute clean path, is a folder the fenced folder is in: a
// folder on its path, which is no link, so it needs no look.
func (f *Fenced) above(p string) bool {
	if f == nil || f.dir == "" {
		return false
	}
	return p == string(filepath.Separator) || strings.HasPrefix(f.dir, p+string(filepath.Separator))
}

// in is the folder's Root for rel, an error when it couldn't be opened.
func (f *Fenced) in(p string) (*Root, error) {
	if f.root == nil {
		return nil, &fs.PathError{Op: "open", Path: p, Err: ErrFenced}
	}
	return f.root, nil
}

// Lstat is what's at p, an absolute path with no link on its way (Resolve's), never what a
// link there leads to: looked up from the folder's descriptor when p is in it.
func (f *Fenced) Lstat(p string) (fs.FileInfo, error) {
	p = filepath.Clean(p)
	rel, ok := f.Inside(p)
	if !ok {
		f.outside("lstat", p)
		return os.Lstat(p)
	}
	r, err := f.in(p)
	if err != nil {
		return nil, err
	}
	return r.Lstat(rel)
}

// Readlink is the target of the link at p, as Lstat looks it up, read and never followed.
func (f *Fenced) Readlink(p string) (string, error) {
	p = filepath.Clean(p)
	rel, ok := f.Inside(p)
	if !ok {
		f.outside("readlink", p)
		return os.Readlink(p)
	}
	r, err := f.in(p)
	if err != nil {
		return "", err
	}
	return r.Readlink(rel)
}

// fencePart is one name of a path Resolve walks, and whether a VM wrote it.
type fencePart struct {
	name string
	vm   bool
}

// fenceParts are p's names, each marked vm.
func fenceParts(p string, vm bool) []fencePart {
	var parts []fencePart
	for name := range strings.SplitSeq(p, string(filepath.Separator)) {
		if name != "" && name != "." {
			parts = append(parts, fencePart{name, vm})
		}
	}
	return parts
}

// fenceWalk is the folder in the fenced folder that Resolve last looked a name up in, by its
// descriptor, at: each name is looked up from its own folder's descriptor, and the next folder
// down opened from it, so walking down a path of N names costs N lookups, never one whole path
// from the fenced folder's descriptor for each name. A folder it isn't at, or just above, after
// a .. or a link's target, is opened again from the fenced folder's descriptor.
type fenceWalk struct {
	f   *Fenced
	at  string // dir's path, "" for none
	dir *Root
}

// close closes the walk's folder.
func (w *fenceWalk) close() {
	if w.dir != nil {
		_ = w.dir.Close()
	}
	w.at, w.dir = "", nil
}

// cost is how many names looking up rel, a path in the fenced folder whose folder is parent,
// walks: one when its folder is the fenced folder or the walk's folder, two when it's a folder
// in the walk's, which it opens first, else one for each name from the fenced folder too.
func (w *fenceWalk) cost(parent, rel string) int {
	prel := filepath.Dir(rel)
	switch {
	case rel == ".", prel == ".", w.dir != nil && w.at == parent:
		return 1
	case w.dir != nil && w.at == filepath.Dir(parent):
		return 2
	}
	return strings.Count(prel, string(filepath.Separator)) + 2
}

// parent is the descriptor of next's folder, next being rel in the fenced folder, which the walk
// moves to.
func (w *fenceWalk) parent(next, rel string) (*Root, error) {
	r, err := w.f.in(next)
	if err != nil {
		return nil, err
	}
	prel, parent := filepath.Dir(rel), filepath.Dir(next)
	switch {
	case prel == ".":
		return r, nil
	case w.dir != nil && w.at == parent:
		return w.dir, nil
	}
	from, name := r, prel
	if w.dir != nil && w.at == filepath.Dir(parent) {
		from, name = w.dir, filepath.Base(parent)
	}
	sub, err := from.OpenDir(name)
	if err != nil {
		return nil, err
	}
	w.close()
	w.at, w.dir = parent, sub
	return sub, nil
}

// lstat is what's at next, rel in the fenced folder when in, looked up from its folder's
// descriptor; else as Lstat looks it up.
func (w *fenceWalk) lstat(next, rel string, in bool) (fs.FileInfo, error) {
	switch {
	case !in:
		return w.f.Lstat(next)
	case rel == ".":
		r, err := w.f.in(next)
		if err != nil {
			return nil, err
		}
		return r.Lstat(".")
	}
	r, err := w.parent(next, rel)
	if err != nil {
		return nil, err
	}
	return r.Lstat(filepath.Base(rel))
}

// readlink is the target of the link at next, looked up as lstat looks it up.
func (w *fenceWalk) readlink(next, rel string, in bool) (string, error) {
	if !in || rel == "." {
		return w.f.Readlink(next)
	}
	r, err := w.parent(next, rel)
	if err != nil {
		return "", err
	}
	return r.Readlink(filepath.Base(rel))
}

// Resolve is p, an absolute path, with each link on its way followed, as the system follows
// them, one name at a time: an absolute path with no link on it. vm says p is a path a VM
// wrote, such as one a file in the folder names. A link in the folder is the VM's too, and so
// is the rest of the path after one, and a name the VM wrote is looked up only in the folder,
// from its descriptor: one that leads out of
// it, a link's target or a .. above it, is ErrFenced, with nothing looked up outside, but for
// the folders the fenced folder is in, which it passes through with no look. A path of yours
// that reaches the folder by a name of its own, which its text doesn't show, is ErrInside, with
// nothing looked up in the folder by that name. Past fenceLinks
// links, it's ELOOP, and for a path or a resolved path longer than PathMax, or past fenceSteps,
// ENAMETOOLONG; once the fence's lookups pass fenceBudget, every Resolve is ErrFenceBudget.
func (f *Fenced) Resolve(p string, vm bool) (string, error) {
	if !filepath.IsAbs(p) {
		return "", &fs.PathError{Op: "resolve", Path: p, Err: fs.ErrInvalid}
	}
	if len(p) > PathMax {
		return "", &fs.PathError{Op: "resolve", Path: p[:64] + "…", Err: syscall.ENAMETOOLONG}
	}
	if f.Spent() {
		return "", &fs.PathError{Op: "resolve", Path: p, Err: ErrFenceBudget}
	}
	if vm {
		if _, ok := f.Inside(filepath.Clean(p)); !ok {
			return "", &fs.PathError{Op: "resolve", Path: p, Err: ErrFenced}
		}
	}
	todo := fenceParts(p, vm)
	done := string(filepath.Separator)
	links, steps := 0, 0
	w := &fenceWalk{f: f}
	defer w.close()
	for len(todo) > 0 {
		part := todo[0]
		todo = todo[1:]
		next := filepath.Join(done, part.name) // done has no link on it, so .. is its folder
		rel, in := f.Inside(next)
		switch {
		case len(next) > PathMax:
			return "", &fs.PathError{Op: "resolve", Path: p, Err: syscall.ENAMETOOLONG}
		case part.vm && !in && !f.above(next):
			return "", &fs.PathError{Op: "resolve", Path: p, Err: ErrFenced}
		case part.name == ".." || part.vm && !in:
			done = next // a folder above the fenced one, on its own path: no link
			continue
		}
		walks := strings.Count(next, string(filepath.Separator)) // a look outside, from /
		if in {
			walks = w.cost(done, rel)
		}
		if steps += walks; steps > fenceSteps {
			return "", &fs.PathError{Op: "resolve", Path: p, Err: syscall.ENAMETOOLONG}
		}
		if f != nil {
			if f.spent += walks; f.spent > fenceBudget {
				return "", &fs.PathError{Op: "resolve", Path: p, Err: ErrFenceBudget}
			}
		}
		fi, err := w.lstat(next, rel, in)
		if err != nil {
			return "", err
		}
		if !in && f.isFolder(fi) {
			return "", &fs.PathError{Op: "resolve", Path: p, Err: fmt.Errorf("%s: %w", next, ErrInside)}
		}
		if fi.Mode()&fs.ModeSymlink == 0 {
			done = next
			continue
		}
		if links++; links > fenceLinks {
			return "", &fs.PathError{Op: "resolve", Path: p, Err: syscall.ELOOP}
		}
		target, err := w.readlink(next, rel, in)
		if err != nil {
			return "", err
		}
		vmLink := in || part.vm
		if vmLink {
			to := target
			if !filepath.IsAbs(to) {
				to = filepath.Join(done, to)
			}
			if _, ok := f.Inside(filepath.Clean(to)); !ok {
				return "", &fs.PathError{Op: "resolve", Path: p, Err: fmt.Errorf("%s: %w", next, ErrFenced)}
			}
		}
		if filepath.IsAbs(target) {
			done = string(filepath.Separator)
		}
		if vmLink {
			// Where the VM's link leads decides where the rest of the path
			// goes, so the rest is the VM's too.
			for i := range todo {
				todo[i].vm = true
			}
		}
		todo = append(fenceParts(target, vmLink), todo...)
	}
	return done, nil
}

// Stat is what's at p once each link on its way, and at its end, is followed (Resolve, vm as
// it takes it), and the path it resolved to.
func (f *Fenced) Stat(p string, vm bool) (fs.FileInfo, string, error) {
	to, err := f.Resolve(p, vm)
	if err != nil {
		return nil, "", err
	}
	fi, err := f.Lstat(to)
	return fi, to, err
}

// Read reads the regular file at p, each link on its way and at its end followed as Resolve
// follows them (vm as it takes it), when it's at most limit bytes long, through no link once
// resolved: never a FIFO, a device or a folder (ErrNotRegular). in says the file is in the
// fenced folder, so a VM wrote it, and the paths it names are the VM's too.
func (f *Fenced) Read(p string, vm bool, limit int64) (data []byte, in bool, err error) {
	to, err := f.Resolve(p, vm)
	if err != nil {
		return nil, false, err
	}
	rel, ok := f.Inside(to)
	if !ok {
		f.outside("open", to)
		data, err = Read(to, limit, Opts{})
		return data, false, err
	}
	r, err := f.in(to)
	if err != nil {
		return nil, true, err
	}
	data, err = r.Read(rel, limit, Opts{})
	return data, true, err
}

// ReadYours reads the regular file at p, a path of yours, each link on its way and at its end
// followed as Resolve follows them, when it's at most limit bytes long, through no link once
// resolved, and only when it's outside the fenced folder: a path that leads into the folder, by
// its text, a link or a name of the folder's own, is ErrInside, and nothing in the folder is
// opened, as what a VM writes there is the VM's to choose. A link in the folder that leads out
// of it is ErrInside too, as the VM chose where it leads.
func (f *Fenced) ReadYours(p string, limit int64) ([]byte, error) {
	to, err := f.Resolve(p, false)
	if errors.Is(err, ErrFenced) {
		return nil, &fs.PathError{Op: "open", Path: p, Err: ErrInside}
	}
	if err != nil {
		return nil, err
	}
	if _, in := f.Inside(to); in {
		return nil, &fs.PathError{Op: "open", Path: p, Err: ErrInside}
	}
	f.outside("open", to)
	return Read(to, limit, Opts{})
}

// OpenDir opens the folder at p, an absolute path with no link on its way (Resolve's), as
// Root.OpenDir does: from the fenced folder's descriptor when p is in it, else from its
// parent's, so a link at p is never followed. Its caller closes it.
func (f *Fenced) OpenDir(p string) (*Root, error) {
	p = filepath.Clean(p)
	rel, ok := f.Inside(p)
	if !ok {
		f.outside("open", p)
		parent, err := OpenRoot(filepath.Dir(p))
		if err != nil {
			return nil, err
		}
		defer func() { _ = parent.Close() }()
		return parent.OpenDir(filepath.Base(p))
	}
	r, err := f.in(p)
	if err != nil {
		return nil, err
	}
	return r.OpenDir(rel)
}
