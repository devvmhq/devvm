//go:build unix

package safefile

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/devvmhq/devvm/internal/skiptest"
)

// fencedTree is a fenced folder, dir, beside a folder out, in root, every
// lookup outside dir traced.
type fencedTree struct {
	t              *testing.T
	root, dir, out string
	fence          *Fenced
	traced         []string
}

func newFencedTree(t *testing.T) *fencedTree {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ft := &fencedTree{t: t, root: root, dir: filepath.Join(root, "p"), out: filepath.Join(root, "out")}
	for _, d := range []string{ft.dir, ft.out, filepath.Join(ft.dir, "sub")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	ft.file(filepath.Join(ft.out, "f"), "out")
	ft.file(filepath.Join(ft.dir, "f"), "in")
	ft.fence = OpenFenced(ft.dir)
	t.Cleanup(func() { _ = ft.fence.Close() })
	ft.fence.Trace = func(_, p string) { ft.traced = append(ft.traced, p) }
	return ft
}

func (ft *fencedTree) file(p, data string) {
	ft.t.Helper()
	if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
		ft.t.Fatal(err)
	}
}

func (ft *fencedTree) link(to, p string) {
	ft.t.Helper()
	if err := os.Symlink(to, p); err != nil {
		ft.t.Fatal(err)
	}
}

// lookedOut reports whether anything below out was looked up since the
// last call.
func (ft *fencedTree) lookedOut() bool {
	defer func() { ft.traced = nil }()
	return slices.ContainsFunc(ft.traced, func(p string) bool { return p == ft.out || strings.HasPrefix(p, ft.out+"/") })
}

// A path in the fenced folder is looked up from its descriptor, a link in
// it followed only while its target stays in it: one that leads out, by an
// absolute target, a .. above the folder or a chain of links, is
// ErrFenced, and nothing outside is looked up. A path the caller says is
// the VM's is the same, and an absolute one into the folder passes the
// folders above it with no look. A link of yours outside the folder is
// followed as the system does, into the folder too, where the folder's own
// links are the VM's. Past fenceLinks links, it's ELOOP.
func TestFencedResolve(t *testing.T) {
	ft := newFencedTree(t)
	d, out := ft.dir, ft.out
	ft.file(filepath.Join(d, "sub", "x"), "x")
	ft.link("f", filepath.Join(d, "rel"))
	ft.link(filepath.Join(d, "sub"), filepath.Join(d, "abs"))
	ft.link(filepath.Join(out, "f"), filepath.Join(d, "outAbs"))
	ft.link("../out/f", filepath.Join(d, "outRel"))
	ft.link("outAbs", filepath.Join(d, "chain"))
	ft.link("../../out/f", filepath.Join(d, "sub", "up"))
	ft.link(filepath.Join("..", "f"), filepath.Join(d, "sub", "back"))
	ft.link("loop2", filepath.Join(d, "loop1"))
	ft.link("loop1", filepath.Join(d, "loop2"))
	ft.link(filepath.Join(d, "rel"), filepath.Join(ft.root, "mine"))
	ft.link(filepath.Join(out, "f"), filepath.Join(ft.root, "mineOut"))
	for _, c := range []struct {
		p       string
		vm      bool
		want    string
		err     error
		outside bool // it's fine to look outside
	}{
		{filepath.Join(d, "f"), false, filepath.Join(d, "f"), nil, false},
		{filepath.Join(d, "rel"), false, filepath.Join(d, "f"), nil, false},
		{filepath.Join(d, "abs", "x"), false, filepath.Join(d, "sub", "x"), nil, false},
		{filepath.Join(d, "sub", "back"), false, filepath.Join(d, "f"), nil, false},
		{filepath.Join(d, "outAbs"), false, "", ErrFenced, false},
		{filepath.Join(d, "outRel"), false, "", ErrFenced, false},
		{filepath.Join(d, "chain"), false, "", ErrFenced, false},
		{filepath.Join(d, "sub", "up"), false, "", ErrFenced, false},
		// A path of yours goes out of the folder by .. after a link of the
		// VM's: where the link leads decides where the .. goes.
		{d + "/abs/../../out/f", false, "", ErrFenced, false},
		{d + "/sub/../../out/f", false, filepath.Join(out, "f"), nil, true},
		{filepath.Join(d, "loop1"), false, "", syscall.ELOOP, false},
		{filepath.Join(d, "gone"), false, "", fs.ErrNotExist, false},
		{filepath.Join(d, "f"), true, filepath.Join(d, "f"), nil, false},
		{filepath.Join(d, "sub", "..", "f"), true, filepath.Join(d, "f"), nil, false},
		{filepath.Join(out, "f"), true, "", ErrFenced, false},
		{filepath.Join(d, "..", "out", "f"), true, "", ErrFenced, false},
		{filepath.Join(ft.root, "mine"), false, filepath.Join(d, "f"), nil, true},
		{filepath.Join(ft.root, "mineOut"), false, filepath.Join(out, "f"), nil, true},
		{filepath.Join(out, "f"), false, filepath.Join(out, "f"), nil, true},
	} {
		ft.traced = nil
		got, err := ft.fence.Resolve(c.p, c.vm)
		if got != c.want || c.err == nil && err != nil || c.err != nil && !errors.Is(err, c.err) {
			t.Errorf("Resolve(%s, vm %v) = %q, %v; want %q, %v", c.p, c.vm, got, err, c.want, c.err)
		}
		if looked := ft.lookedOut(); looked && !c.outside {
			t.Errorf("Resolve(%s, vm %v) looked outside", c.p, c.vm)
		}
	}
	// A path the VM wrote into the folder passes the folders above it with
	// no look at all.
	ft.traced = nil
	if got, err := ft.fence.Resolve(filepath.Join(d, "f"), true); err != nil || got != filepath.Join(d, "f") || len(ft.traced) != 0 {
		t.Errorf("an absolute path of the VM's: %q, %v, traced %q", got, err, ft.traced)
	}
	if _, err := ft.fence.Resolve("relative", false); err == nil {
		t.Error("a relative path")
	}
}

// Read reads only a regular file, at once: a FIFO, a link to one or a
// folder is ErrNotRegular, a link out of the folder ErrFenced, unread; a
// file outside it is read as the system finds it. A fence whose folder
// couldn't be opened fails every lookup in it, and the zero fence fences
// nothing.
func TestFencedRead(t *testing.T) {
	ft := newFencedTree(t)
	d := ft.dir
	if err := syscall.Mkfifo(filepath.Join(d, "fifo"), 0o600); err != nil {
		t.Fatal(err)
	}
	ft.link("fifo", filepath.Join(d, "toFifo"))
	ft.link(filepath.Join(ft.out, "f"), filepath.Join(d, "out"))
	for p, want := range map[string]error{
		filepath.Join(d, "f"):      nil,
		filepath.Join(d, "fifo"):   ErrNotRegular,
		filepath.Join(d, "toFifo"): ErrNotRegular,
		filepath.Join(d, "sub"):    ErrNotRegular,
		filepath.Join(d, "out"):    ErrFenced,
		filepath.Join(ft.out, "f"): nil,
	} {
		b, in, err := ft.fence.Read(p, false, 100)
		if want == nil && (err != nil || len(b) == 0 || in != strings.HasPrefix(p, d)) || want != nil && !errors.Is(err, want) {
			t.Errorf("Read(%s) = %q, in %v, %v; want %v", p, b, in, err, want)
		}
	}
	ft.traced = nil
	if _, _, err := ft.fence.Read(filepath.Join(ft.out, "f"), true, 100); !errors.Is(err, ErrFenced) || ft.lookedOut() {
		t.Errorf("a VM's path out of the folder: %v", err)
	}
	if _, _, err := ft.fence.Read(filepath.Join(d, "f"), false, 1); !errors.Is(err, ErrTooLong) {
		t.Errorf("past its cap: %v", err)
	}
	if fi, to, err := ft.fence.Stat(filepath.Join(d, "toFifo"), false); err != nil || to != filepath.Join(d, "fifo") || fi.Mode()&fs.ModeNamedPipe == 0 {
		t.Errorf("Stat of a link to a FIFO: %v, %q, %v", fi, to, err)
	}
	gone := OpenFenced(filepath.Join(ft.root, "gone"))
	defer func() { _ = gone.Close() }()
	if _, _, err := gone.Read(filepath.Join(ft.root, "gone", "f"), false, 100); !errors.Is(err, ErrFenced) {
		t.Errorf("a folder not opened: %v", err)
	}
	var none *Fenced
	if b, _, err := none.Read(filepath.Join(d, "f"), false, 100); err != nil || string(b) != "in" || none.Dir() != "" || none.Close() != nil {
		t.Errorf("no fence: %q, %v", b, err)
	}
	if _, err := none.Resolve(filepath.Join(d, "f"), true); !errors.Is(err, ErrFenced) {
		t.Errorf("a path of the VM's with no fence: %v", err)
	}
}

// ReadYours reads a file of yours outside the folder, through a link of
// yours too, and none that leads into it: by its path, a link of yours, a
// link in it that leads out, which isn't looked up, or another case of the
// folder's name on a volume that ignores case, which Resolve knows by the
// folder's identity. A FIFO there isn't opened.
func TestFencedReadYours(t *testing.T) {
	ft := newFencedTree(t)
	d := ft.dir
	if err := syscall.Mkfifo(filepath.Join(d, "fifo"), 0o600); err != nil {
		t.Fatal(err)
	}
	ft.link(filepath.Join(d, "f"), filepath.Join(ft.root, "mine"))
	ft.link(filepath.Join(ft.out, "f"), filepath.Join(ft.root, "mineOut"))
	ft.link(filepath.Join(ft.out, "f"), filepath.Join(d, "out"))
	if b, err := ft.fence.ReadYours(filepath.Join(ft.root, "mineOut"), 100); err != nil || string(b) != "out" {
		t.Errorf("a file of yours outside: %q, %v", b, err)
	}
	for _, p := range []string{
		filepath.Join(d, "f"),
		filepath.Join(d, "fifo"),
		filepath.Join(ft.root, "mine"),
		filepath.Join(d, "out"),
	} {
		ft.traced = nil
		if b, err := ft.fence.ReadYours(p, 100); !errors.Is(err, ErrInside) || b != nil || ft.lookedOut() {
			t.Errorf("ReadYours(%s) = %q, %v", p, b, err)
		}
	}
	other := filepath.Join(ft.root, "P", "f")
	if _, err := os.Stat(other); err != nil {
		skiptest.Skip(t, skiptest.FSLacks("case-folding"), "its last checks name the folder in another case")
	}
	if _, err := ft.fence.Resolve(other, false); !errors.Is(err, ErrInside) {
		t.Errorf("another case of the folder's name: %v", err)
	}
	if _, err := ft.fence.ReadYours(other, 100); !errors.Is(err, ErrInside) {
		t.Errorf("ReadYours of another case: %v", err)
	}
}

// A path a VM wrote costs a bounded number of lookups to resolve: one
// longer than PathMax is ENAMETOOLONG, as is one whose names, walked from
// the folder's descriptor, pass fenceSteps, such as a path that goes up a
// deep folder and down again, again and again, each time opening its
// folder again from the fenced folder's; one within the bounds resolves.
func TestFencedBounds(t *testing.T) {
	ft := newFencedTree(t)
	deep := ft.dir
	for range 200 {
		deep = filepath.Join(deep, "a")
	}
	if err := os.MkdirAll(deep, 0o700); err != nil {
		t.Fatal(err)
	}
	down := strings.Repeat("a/", 200) + strings.Repeat("../", 200)
	again := strings.Repeat("a/", 200) + strings.Repeat("../../a/a/", 300) // 3,400 bytes, past fenceSteps
	for _, c := range []struct {
		p   string
		err error
	}{
		{ft.dir + "/" + strings.Repeat("x", PathMax), syscall.ENAMETOOLONG},
		{ft.dir + "/" + again + "f", syscall.ENAMETOOLONG},
		{ft.dir + "/" + down + "f", nil},
		{ft.dir + "/" + strings.Repeat(down, 3) + "f", nil},
	} {
		_, err := ft.fence.Resolve(c.p, true)
		if c.err == nil && err != nil || c.err != nil && !errors.Is(err, c.err) {
			t.Errorf("Resolve(%d bytes) = %v, want %v", len(c.p), err, c.err)
		}
	}
}

// Walking down a path costs one or two names for each of its names, each
// looked up from its own folder's descriptor, so a path 400 folders deep
// (under macOS's 1,024-byte limit) resolves, at a cost that grows with its
// depth, not its square, which would pass fenceSteps.
func TestFencedLinear(t *testing.T) {
	ft := newFencedTree(t)
	deep := ft.dir + strings.Repeat("/a", 400)
	if err := os.MkdirAll(deep, 0o700); err != nil {
		t.Fatal(err)
	}
	ft.file(filepath.Join(deep, "f"), "deep")
	got, err := ft.fence.Resolve(filepath.Join(deep, "f"), true)
	if err != nil || got != filepath.Join(deep, "f") || ft.fence.spent > 2*401 {
		t.Errorf("Resolve(400 folders deep) = %q, %v, after %d names", got, err, ft.fence.spent)
	}
}

// The names all of a fence's lookups walk are bounded too: resolving a
// costly path within its own bound again and again passes fenceBudget,
// after which every Resolve fails at once (ErrFenceBudget, Spent).
func TestFencedBudget(t *testing.T) {
	ft := newFencedTree(t)
	deep := ft.dir
	for range 150 {
		deep = filepath.Join(deep, "a")
	}
	if err := os.MkdirAll(deep, 0o700); err != nil {
		t.Fatal(err)
	}
	costly := ft.dir + "/" + strings.Repeat("a/", 150) + strings.Repeat("../", 150) + "f"
	tries := 0
	for ; tries < fenceBudget && !ft.fence.Spent(); tries++ {
		if _, err := ft.fence.Resolve(costly, true); err != nil && !errors.Is(err, ErrFenceBudget) {
			t.Fatal(err)
		}
	}
	if !ft.fence.Spent() || tries > fenceBudget/150+2 {
		t.Fatalf("spent %v after %d tries", ft.fence.Spent(), tries)
	}
	if _, err := ft.fence.Resolve(filepath.Join(ft.dir, "f"), false); !errors.Is(err, ErrFenceBudget) {
		t.Errorf("once spent: %v", err)
	}
}

// OpenDir opens a folder in the fenced folder from its descriptor, and
// one outside it from its parent's, never through a link at its end.
func TestFencedOpenDir(t *testing.T) {
	ft := newFencedTree(t)
	ft.link(ft.out, filepath.Join(ft.root, "outLink"))
	for p, ok := range map[string]bool{
		ft.dir:                            true,
		filepath.Join(ft.dir, "sub"):      true,
		ft.out:                            true,
		filepath.Join(ft.dir, "f"):        false,
		filepath.Join(ft.root, "outLink"): false,
	} {
		r, err := ft.fence.OpenDir(p)
		if (err == nil) != ok {
			t.Errorf("OpenDir(%s): %v", p, err)
		}
		if r != nil {
			_ = r.Close()
		}
	}
	if rel, ok := ft.fence.Inside(ft.dir); !ok || rel != "." {
		t.Errorf("Inside(dir) = %q, %v", rel, ok)
	}
	if _, ok := ft.fence.Inside(ft.dir + "x"); ok {
		t.Error("a sibling is inside")
	}
}

// A fence whose folder couldn't be opened fails each lookup in it, by its
// path or along a path through it, and looks nothing up; a fence's own
// lookups of a path in the folder, a path through a file and a path of
// yours outside it fail as the system does.
func TestFencedFails(t *testing.T) {
	ft := newFencedTree(t)
	gone := OpenFenced(filepath.Join(ft.root, "gone"))
	defer func() { _ = gone.Close() }()
	in := filepath.Join(ft.root, "gone", "a", "b")
	if _, err := gone.Lstat(in); !errors.Is(err, ErrFenced) {
		t.Errorf("Lstat in a folder not opened: %v", err)
	}
	if _, err := gone.Readlink(in); !errors.Is(err, ErrFenced) {
		t.Errorf("Readlink in a folder not opened: %v", err)
	}
	if _, err := gone.OpenDir(in); !errors.Is(err, ErrFenced) {
		t.Errorf("OpenDir in a folder not opened: %v", err)
	}
	for _, p := range []string{filepath.Join(ft.root, "gone"), in} {
		if _, err := gone.Resolve(p, false); !errors.Is(err, ErrFenced) {
			t.Errorf("Resolve(%s) in a folder not opened: %v", p, err)
		}
	}
	d := ft.dir
	for p, want := range map[string]error{
		filepath.Join(d, "f", "x", "y"):  syscall.ENOTDIR,
		filepath.Join(d, "gone"):         fs.ErrNotExist,
		filepath.Join(ft.root, "nofile"): fs.ErrNotExist,
	} {
		if _, _, err := ft.fence.Stat(p, false); !errors.Is(err, want) {
			t.Errorf("Stat(%s) = %v, want %v", p, err, want)
		}
	}
	if _, err := ft.fence.ReadYours(filepath.Join(ft.root, "nofile"), 100); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("ReadYours of nothing: %v", err)
	}
	if _, err := ft.fence.OpenDir(filepath.Join(ft.root, "nofolder", "x")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("OpenDir under nothing: %v", err)
	}
	ft.link("f", filepath.Join(ft.out, "l"))
	if to, err := ft.fence.Readlink(filepath.Join(ft.out, "l")); err != nil || to != "f" {
		t.Errorf("Readlink outside: %q, %v", to, err)
	}
	var none *Fenced
	if none.above("/") {
		t.Error("no fence is above /")
	}
}
