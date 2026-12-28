//go:build unix

package safefile

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// within runs f, failing the test when it takes more than a few seconds: a read that waits on a
// FIFO never returns.
func within(t *testing.T, name string, f func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- f() }()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatalf("%s waits", name)
		return nil
	}
}

// folder makes a folder of every kind of name a VM can leave: a file, links to it and out of the
// folder, a FIFO, a link to a device, a folder, a file past the cap, and a link through a folder.
func folder(t *testing.T) (dir, outside string) {
	t.Helper()
	dir, outside = t.TempDir(), filepath.Join(t.TempDir(), "outside")
	must(t, os.WriteFile(outside, []byte("outside\n"), 0o600))
	must(t, os.WriteFile(filepath.Join(dir, "file"), []byte("file\n"), 0o600))
	must(t, os.WriteFile(filepath.Join(dir, "big"), bytes.Repeat([]byte("x"), 65), 0o600))
	must(t, os.Symlink("file", filepath.Join(dir, "link")))
	must(t, os.Symlink(outside, filepath.Join(dir, "out")))
	must(t, os.Symlink("/dev/zero", filepath.Join(dir, "zero")))
	must(t, syscall.Mkfifo(filepath.Join(dir, "fifo"), 0o600))
	must(t, os.Mkdir(filepath.Join(dir, "sub"), 0o700))
	must(t, os.WriteFile(filepath.Join(dir, "sub", "file"), []byte("sub\n"), 0o600))
	must(t, os.Symlink("sub", filepath.Join(dir, "sublink")))
	must(t, os.Symlink(filepath.Dir(outside), filepath.Join(dir, "outdir")))
	return dir, outside
}

// Read, and a Root's, reads a regular file within its cap; refuses a FIFO, a device, a folder
// and a file past the cap, each with its error, without waiting; and follows a link at the end
// only with Follow, beneath a Root only to a file in it.
func TestRead(t *testing.T) {
	t.Parallel()
	dir, _ := folder(t)
	root, err := OpenRoot(dir)
	must(t, err)
	t.Cleanup(func() { _ = root.Close() })
	const limit = 64
	for _, c := range []struct {
		name   string
		o      Opts
		want   string // the file's text, or "" for an error
		err    error  // the error it wraps, when it's one of this package's
		inRoot string // what the Root gives, when it differs: "!" for an error
	}{
		{name: "file", want: "file\n"},
		{name: "big", err: ErrTooLong},
		{name: "fifo", err: ErrNotRegular},
		{name: "fifo", o: Opts{Follow: true}, err: ErrNotRegular},
		{name: "sub", err: ErrNotRegular},
		{name: "link", err: ErrNotRegular},
		{name: "link", o: Opts{Follow: true}, want: "file\n"},
		{name: "out", err: ErrNotRegular},
		{name: "out", o: Opts{Follow: true}, want: "outside\n", inRoot: "!"},
		{name: "zero", err: ErrNotRegular},
		{name: "zero", o: Opts{Follow: true}, err: ErrNotRegular, inRoot: "!"},
		// A link on the way: followed, beneath a Root only to a folder in it.
		{name: "sublink/file", want: "sub\n"},
		{name: "outdir/outside", want: "outside\n", inRoot: "!"},
		{name: "fifo/file", inRoot: "!"},
		{name: "missing", err: fs.ErrNotExist},
	} {
		check := func(how string, got []byte, err error, want string, wantErr error) {
			t.Helper()
			switch {
			case want != "" && (err != nil || string(got) != want):
				t.Errorf("%s(%s, %+v) = %q, %v, want %q", how, c.name, c.o, got, err, want)
			case want == "" && err == nil:
				t.Errorf("%s(%s, %+v) = %q, want an error", how, c.name, c.o, got)
			case wantErr != nil && !errors.Is(err, wantErr):
				t.Errorf("%s(%s, %+v) = %v, want %v", how, c.name, c.o, err, wantErr)
			}
		}
		var got []byte
		err := within(t, c.name, func() (err error) { got, err = Read(filepath.Join(dir, c.name), limit, c.o); return err })
		check("Read", got, err, c.want, c.err)
		want, wantErr := c.want, c.err
		if c.inRoot == "!" {
			want, wantErr = "", nil
		}
		err = within(t, c.name, func() (err error) { got, err = root.Read(c.name, limit, c.o); return err })
		check("Root.Read", got, err, want, wantErr)
	}
}

// An error names the file it's about.
// Write opens a regular file to write it too, and refuses a link at the path's end, a FIFO
// without waiting on it, and a folder, as a read does.
func TestOpenWrite(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "a.log")
	if err := os.WriteFile(path, []byte("abc"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := Open(path, Opts{Write: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte("x"), 1); err != nil {
		t.Errorf("write: %v", err)
	}
	_ = f.Close()
	if b, _ := os.ReadFile(path); string(b) != "axc" { //nolint:gosec // the test's own file
		t.Errorf("file %q", b)
	}
	link, fifo := filepath.Join(dir, "link"), filepath.Join(dir, "fifo")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{link, fifo, dir} {
		if f, err := Open(p, Opts{Write: true}); err == nil {
			_ = f.Close()
			t.Errorf("%s: opened", p)
		}
	}
}

func TestReadErrorNamesFile(t *testing.T) {
	t.Parallel()
	dir, _ := folder(t)
	root, err := OpenRoot(dir)
	must(t, err)
	defer func() { _ = root.Close() }()
	for _, name := range []string{"fifo", "big", "link"} {
		p := filepath.Join(dir, name)
		if _, err := Read(p, 64, Opts{}); err == nil || !bytes.Contains([]byte(err.Error()), []byte(p)) {
			t.Errorf("Read(%s) = %v", name, err)
		}
		if _, err := root.Read(name, 64, Opts{}); err == nil || !bytes.Contains([]byte(err.Error()), []byte(p)) {
			t.Errorf("Root.Read(%s) = %v", name, err)
		}
	}
}

// A file at its cap is read whole; one that grows past it once open is refused.
func TestReadAllCap(t *testing.T) {
	t.Parallel()
	p := filepath.Join(t.TempDir(), "f")
	must(t, os.WriteFile(p, []byte("12345"), 0o600))
	if b, err := Read(p, 5, Opts{}); err != nil || string(b) != "12345" {
		t.Errorf("at its cap: %q, %v", b, err)
	}
	f, err := Open(p, Opts{})
	must(t, err)
	defer func() { _ = f.Close() }()
	w, err := os.OpenFile(p, os.O_WRONLY|os.O_APPEND, 0) //nolint:gosec // the test's own file
	must(t, err)
	_, err = w.WriteString("678")
	must(t, errors.Join(err, w.Close()))
	if b, err := f.ReadAll(6); !errors.Is(err, ErrTooLong) {
		t.Errorf("grown past its cap: %q, %v", b, err)
	}
}

// OneLink refuses a file with another hard link, which is read without it.
func TestOneLink(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	p, other := filepath.Join(dir, "f"), filepath.Join(dir, "g")
	must(t, os.WriteFile(p, []byte("x"), 0o600))
	if _, err := Read(p, 1, Opts{OneLink: true}); err != nil {
		t.Errorf("one link: %v", err)
	}
	must(t, os.Link(p, other))
	if _, err := Read(p, 1, Opts{OneLink: true}); !errors.Is(err, ErrLinked) {
		t.Errorf("two links: %v, want ErrLinked", err)
	}
	if b, err := Read(p, 1, Opts{}); err != nil || string(b) != "x" {
		t.Errorf("two links without OneLink: %q, %v", b, err)
	}
}

// Checked takes a regular file its caller opened, and refuses a folder, a FIFO and, with
// OneLink, a file with another hard link, closing what it refuses.
func TestChecked(t *testing.T) {
	t.Parallel()
	dir, _ := folder(t)
	must(t, os.Link(filepath.Join(dir, "file"), filepath.Join(dir, "file2")))
	open := func(name string) *os.File {
		t.Helper()
		f, err := os.OpenFile(filepath.Join(dir, name), os.O_RDONLY|syscall.O_NONBLOCK, 0) //nolint:gosec // the test's own files
		must(t, err)
		return f
	}
	f, err := Checked(open("big"), Opts{})
	must(t, err)
	if b, err := f.ReadAll(64); !errors.Is(err, ErrTooLong) || b != nil {
		t.Errorf("past its cap: %q, %v", b, err)
	}
	_ = f.Close()
	for _, c := range []struct {
		name string
		o    Opts
		err  error
	}{{"sub", Opts{}, ErrNotRegular}, {"fifo", Opts{}, ErrNotRegular}, {"file2", Opts{OneLink: true}, ErrLinked}} {
		raw := open(c.name)
		if _, err := Checked(raw, c.o); !errors.Is(err, c.err) {
			t.Errorf("%s: %v, want %v", c.name, err, c.err)
		}
		if err := raw.Close(); !errors.Is(err, os.ErrClosed) {
			t.Errorf("%s: left open (%v)", c.name, err)
		}
	}
}

// A file swapped for a FIFO, a link out or back as it's read never holds the reader: each read
// gives the file or an error.
func TestSwapDuringOpen(t *testing.T) {
	t.Parallel()
	dir, spare := t.TempDir(), t.TempDir()
	target := filepath.Join(dir, "f")
	stop, swapped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(swapped)
		file, fifo, link := filepath.Join(spare, "file"), filepath.Join(spare, "fifo"), filepath.Join(spare, "link")
		for {
			select {
			case <-stop:
				return
			default:
			}
			if os.WriteFile(file, []byte("file\n"), 0o600) != nil || os.Rename(file, target) != nil ||
				syscall.Mkfifo(fifo, 0o600) != nil || os.Rename(fifo, target) != nil ||
				os.Symlink("/dev/zero", link) != nil || os.Rename(link, target) != nil {
				return
			}
		}
	}()
	defer func() { close(stop); <-swapped }()
	root, err := OpenRoot(dir)
	must(t, err)
	defer func() { _ = root.Close() }()
	reads := map[string]func() ([]byte, error){
		"Read":              func() ([]byte, error) { return Read(target, 64, Opts{}) },
		"Read, Follow":      func() ([]byte, error) { return Read(target, 64, Opts{Follow: true}) },
		"Root.Read":         func() ([]byte, error) { return root.Read("f", 64, Opts{}) },
		"Root.Read, Follow": func() ([]byte, error) { return root.Read("f", 64, Opts{Follow: true}) },
		"Root.FS's Open":    func() ([]byte, error) { return fs.ReadFile(root.FS(), "f") },
		"Open, then read":   func() ([]byte, error) { f, err := Open(target, Opts{}); return closeRead(f, err) },
	}
	for name, read := range reads {
		_ = within(t, name, func() error {
			for end := time.Now().Add(300 * time.Millisecond); time.Now().Before(end); {
				if b, err := read(); err == nil && string(b) != "file\n" {
					return errors.New(string(b))
				}
			}
			return nil
		})
	}
}

// A Root's Open, without Follow, refuses a file swapped for another between its look at the name
// and its open, and opens the file when nothing changed: TestSwapDuringOpen's swaps land there
// only by chance.
func TestRootOpenSwappedAfterLook(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	p, other := filepath.Join(dir, "f"), filepath.Join(dir, "g")
	must(t, os.WriteFile(p, []byte("f"), 0o600))
	root, err := OpenRoot(dir)
	must(t, err)
	defer func() { _ = root.Close() }()
	root.looked = func() {
		must(t, os.WriteFile(other, []byte("g"), 0o600))
		must(t, os.Rename(other, p))
	}
	if b, err := root.Read("f", 64, Opts{}); !errors.Is(err, ErrNotRegular) {
		t.Errorf("swapped after the look: %q, %v, want ErrNotRegular", b, err)
	}
	root.looked = func() {}
	if b, err := root.Read("f", 64, Opts{}); err != nil || string(b) != "g" {
		t.Errorf("unchanged: %q, %v", b, err)
	}
}

// OpenDir opens a folder, never a link to one, in the root or out of it,
// nor a file; and a folder swapped for a link to another while it's
// opened is never the one opened, so a walk from it reads only what's
// below the folder listed.
func TestOpenDir(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	must(t, os.MkdirAll(filepath.Join(dir, "d"), 0o700))
	must(t, os.MkdirAll(filepath.Join(dir, "other"), 0o700))
	must(t, os.WriteFile(filepath.Join(dir, "other", "secret"), []byte("s"), 0o600))
	must(t, os.WriteFile(filepath.Join(dir, "d", "mine"), []byte("m"), 0o600))
	must(t, os.WriteFile(filepath.Join(dir, "file"), nil, 0o600))
	must(t, os.Symlink("other", filepath.Join(dir, "in")))
	must(t, os.Symlink(t.TempDir(), filepath.Join(dir, "out")))
	root, err := OpenRoot(dir)
	must(t, err)
	defer func() { _ = root.Close() }()
	d, err := root.OpenDir("d")
	must(t, err)
	if entries, err := d.ReadDir(); err != nil || len(entries) != 1 || entries[0].Name() != "mine" {
		t.Errorf("ReadDir = %v, %v", entries, err)
	}
	if fi, err := d.Stat(); err != nil || !fi.IsDir() {
		t.Errorf("Stat = %v, %v", fi, err)
	}
	_ = d.Close()
	if fi, err := root.Lstat("in"); err != nil || fi.Mode()&fs.ModeSymlink == 0 {
		t.Errorf("Lstat(in) = %v, %v", fi, err)
	}
	if target, err := root.Readlink("in"); err != nil || target != "other" {
		t.Errorf("Readlink(in) = %q, %v", target, err)
	}
	if _, err := OpenRoot(filepath.Join(dir, "gone")); err == nil {
		t.Error("OpenRoot(gone) opened")
	}
	must(t, syscall.Mkfifo(filepath.Join(dir, "fifo"), 0o600))
	_ = within(t, "OpenDir and OpenRoot on a FIFO", func() error {
		for _, name := range []string{"in", "out", "file", "gone", "fifo"} {
			if s, err := root.OpenDir(name); err == nil {
				_ = s.Close()
				t.Errorf("OpenDir(%s) opened", name)
			}
		}
		if _, err := OpenRoot(filepath.Join(dir, "fifo")); err == nil {
			t.Error("OpenRoot(fifo) opened")
		}
		return nil
	})
	stop, swapped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(swapped)
		d, aside, link := filepath.Join(dir, "d"), filepath.Join(dir, "d-aside"), filepath.Join(dir, "d-link")
		for {
			select {
			case <-stop:
				return
			default:
			}
			if os.Rename(d, aside) != nil || os.Symlink("other", link) != nil || os.Rename(link, d) != nil ||
				os.Remove(d) != nil || os.Rename(aside, d) != nil {
				return
			}
		}
	}()
	defer func() { close(stop); <-swapped }()
	_ = within(t, "OpenDir during a swap", func() error {
		for end := time.Now().Add(300 * time.Millisecond); time.Now().Before(end); {
			s, err := root.OpenDir("d")
			if err != nil {
				continue
			}
			entries, _ := s.ReadDir()
			_ = s.Close()
			if len(entries) == 1 && entries[0].Name() == "secret" {
				return errors.New("opened the folder a link led to")
			}
		}
		return nil
	})
}

// ChmodDir sets a folder's mode, one of mode 0 too, and refuses a link to
// one, in the root or out of it, and a file, which keep theirs.
func TestChmodDir(t *testing.T) {
	t.Parallel()
	dir, out := t.TempDir(), t.TempDir()
	must(t, os.Mkdir(filepath.Join(dir, "shut"), 0))
	must(t, os.Mkdir(filepath.Join(dir, "other"), 0o750))
	must(t, os.Chmod(out, 0o750)) //nolint:gosec // the test's own folder
	must(t, os.WriteFile(filepath.Join(dir, "file"), nil, 0o600))
	must(t, os.Symlink("other", filepath.Join(dir, "in")))
	must(t, os.Symlink(out, filepath.Join(dir, "out")))
	root, err := OpenRoot(dir)
	must(t, err)
	defer func() { _ = root.Close() }()
	must(t, root.ChmodDir("shut", 0o700))
	for _, name := range []string{"in", "out", "file"} {
		if err := root.ChmodDir(name, 0o700); !errors.Is(err, ErrSwapped) {
			t.Errorf("ChmodDir(%s) = %v, want ErrSwapped", name, err)
		}
	}
	if err := root.ChmodDir("gone", 0o700); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("ChmodDir(gone) = %v", err)
	}
	for path, want := range map[string]fs.FileMode{
		filepath.Join(dir, "shut"): 0o700, filepath.Join(dir, "other"): 0o750, filepath.Join(dir, "file"): 0o600, out: 0o750,
	} {
		if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != want {
			t.Errorf("%s: %v, %v, want %v", path, fi, err, want)
		}
	}
}

func closeRead(f *File, err error) ([]byte, error) {
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return f.ReadAll(64)
}

// A Root's FS opens regular files, and folders to list but never through a link at the name's
// end, and lists and stats what's there without opening it.
func TestRootFS(t *testing.T) {
	t.Parallel()
	dir, _ := folder(t)
	root, err := OpenRoot(dir)
	must(t, err)
	defer func() { _ = root.Close() }()
	fsys := root.FS()
	if b, err := fs.ReadFile(fsys, "sub/file"); err != nil || string(b) != "sub\n" {
		t.Errorf("ReadFile(sub/file) = %q, %v", b, err)
	}
	if b, err := fs.ReadFile(fsys, "link"); err != nil || string(b) != "file\n" {
		t.Errorf("ReadFile(link) = %q, %v", b, err)
	}
	for _, name := range []string{"fifo", "sublink"} {
		if err := within(t, name, func() error { _, err := fsys.Open(name); return err }); !errors.Is(err, ErrNotRegular) {
			t.Errorf("Open(%s) = %v, want ErrNotRegular", name, err)
		}
	}
	for _, name := range []string{"sub", "."} {
		f, err := fsys.Open(name)
		must(t, err)
		d, ok := f.(fs.ReadDirFile)
		if !ok {
			t.Fatalf("Open(%s) isn't a folder to list", name)
		}
		es, err := d.ReadDir(1)
		if err != nil || len(es) != 1 {
			t.Errorf("Open(%s)'s first entry: %v, %v", name, es, err)
		}
		if _, err := f.Read(make([]byte, 1)); err == nil {
			t.Errorf("Open(%s) read as a file", name)
		}
		_ = f.Close()
	}
	for _, name := range []string{"out", "outdir", "/etc/passwd", "../x"} {
		if _, err := fsys.Open(name); err == nil {
			t.Errorf("Open(%s) opened", name)
		}
	}
	if fi, err := fs.Stat(fsys, "fifo"); err != nil || fi.Mode()&fs.ModeNamedPipe == 0 {
		t.Errorf("Stat(fifo) = %v, %v", fi, err)
	}
	var names []string
	must(t, fs.WalkDir(fsys, ".", func(p string, _ fs.DirEntry, err error) error {
		names = append(names, p)
		return err
	}))
	if want := []string{".", "big", "fifo", "file", "link", "out", "outdir", "sub", "sub/file", "sublink", "zero"}; !slices.Equal(names, want) {
		t.Errorf("WalkDir = %v, want %v", names, want)
	}
}

// A Root's writes act beneath it, by name, through no link: MakeDir makes
// a folder, or opens the one there, and refuses a file there, or a link,
// even one to a folder outside;
// Create makes a new file and refuses anything there, a link included;
// Rename replaces what's at the new name; Remove takes a link itself
// away, never what it leads to; Chmod sets the root's own mode; and Dir
// is the root's own folder.
func TestRootWrites(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(t.TempDir(), "out")
	must(t, os.WriteFile(out, []byte("out"), 0o600))
	r, err := OpenRoot(dir)
	must(t, err)
	defer func() { _ = r.Close() }()
	sub, err := r.MakeDir("sub", 0o700)
	must(t, err)
	must(t, sub.Close())
	again, err := r.MakeDir("sub", 0o700)
	must(t, err)
	must(t, again.Close())
	must(t, os.Symlink(out, filepath.Join(dir, "link")))
	if sub, err := r.MakeDir("link", 0o700); err == nil {
		_ = sub.Close()
		t.Error("MakeDir on a link")
	}
	f, err := r.Create("new", 0o600)
	must(t, err)
	_, err = f.WriteString("new")
	must(t, errors.Join(err, f.Close()))
	for _, name := range []string{"new", "link"} {
		if f, err := r.Create(name, 0o600); err == nil {
			_ = f.Close()
			t.Errorf("Create over %s", name)
		}
	}
	if sub, err := r.MakeDir("new", 0o700); err == nil {
		_ = sub.Close()
		t.Error("MakeDir on a file")
	}
	must(t, r.Rename("new", "link"))
	if b, err := os.ReadFile(filepath.Join(dir, "link")); err != nil || string(b) != "new" { //nolint:gosec // the test's own
		t.Errorf("after Rename: %q, %v", b, err)
	}
	if b, err := os.ReadFile(out); err != nil || string(b) != "out" { //nolint:gosec // the test's own
		t.Errorf("what the link led to: %q, %v", b, err)
	}
	must(t, os.Symlink(out, filepath.Join(dir, "link2")))
	must(t, r.Remove("link2"))
	if _, err := os.Stat(out); err != nil {
		t.Errorf("Remove of a link: %v", err)
	}
	must(t, r.Chmod(0o750))
	if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o750 {
		t.Errorf("Chmod: %v, %v", fi, err)
	}
	d, err := r.Dir()
	must(t, err)
	defer func() { _ = d.Close() }()
	if fi, err := d.Stat(); err != nil || !fi.IsDir() {
		t.Errorf("Dir: %v, %v", fi, err)
	}
}

// ReadDirN reads at most n entries of a folder with more, all of one with
// fewer, each a link's own type, and only the root's own folder; a FIFO in
// the folder's place fails OpenRoot at once.
func TestReadDirN(t *testing.T) {
	dir, _ := folder(t)
	r, err := OpenRoot(dir)
	must(t, err)
	defer func() { _ = r.Close() }()
	es, err := r.ReadDirN(3)
	if err != nil || len(es) != 3 {
		t.Errorf("ReadDirN(3) of nine names: %d, %v", len(es), err)
	}
	all, err := r.ReadDirN(100)
	names := make([]string, 0, len(all))
	for _, e := range all {
		names = append(names, e.Name())
		if e.Name() == "out" && e.Type()&fs.ModeSymlink == 0 {
			t.Errorf("out is %v, want a link", e.Type())
		}
	}
	slices.Sort(names)
	want := []string{"big", "fifo", "file", "link", "out", "outdir", "sub", "sublink", "zero"}
	if err != nil || !slices.Equal(names, want) {
		t.Errorf("ReadDirN(100) = %q, %v, want %q", names, err, want)
	}
	empty, err := OpenRoot(t.TempDir())
	must(t, err)
	defer func() { _ = empty.Close() }()
	if es, err := empty.ReadDirN(3); len(es) != 0 || err != nil {
		t.Errorf("ReadDirN of an empty folder: %v, %v", es, err)
	}
	// A folder its user can't read is its error, as os.File's ReadDir gives.
	locked := t.TempDir()
	shut, err := OpenRoot(locked)
	must(t, err)
	defer func() { _ = shut.Close() }()
	must(t, os.Chmod(locked, 0))
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) }) //nolint:gosec // G302: a folder, owner-only, given back for the test's cleanup
	if _, err := shut.ReadDirN(3); err == nil && os.Geteuid() != 0 {
		t.Error("ReadDirN of a folder of mode 000")
	}
	fifo := filepath.Join(t.TempDir(), "fifo")
	must(t, syscall.Mkfifo(fifo, 0o600))
	if err := within(t, "OpenRoot of a FIFO", func() error {
		r, err := OpenRoot(fifo)
		if err == nil {
			_ = r.Close()
		}
		return err
	}); err == nil {
		t.Error("OpenRoot of a FIFO")
	}
}
