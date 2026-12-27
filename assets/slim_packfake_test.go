package assets

import (
	"bytes"
	"crypto/sha256"
	"encoding/gob"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The commands that a layer's pack runs and a test can't, as they need
// root, Linux or a real VM: the test binary itself, run under their names
// by the scripts packHarness puts on the two PATHs. Overlay attributes
// and whiteouts, which only root can make, are kept beside the files, in
// a fakeMarks that the fakes of tar, getfattr, setfattr, find, stat,
// mkfs.erofs and mount share.

// fakeEnv names the command that the test binary stands for, and
// fakeDirEnv the harness's folder.
const (
	fakeEnv    = "DEVVM_PACK_FAKE"
	fakeDirEnv = "DEVVM_PACK_DIR"
)

// fakeOut is the standard output of a command that the test binary stands
// for, and fakeErr its standard error.
func fakeOut() *os.File { return os.Stdout } //nolint:forbidigo // a fake command's own output, which the script under test reads
func fakeErr() *os.File { return os.Stderr } //nolint:forbidigo // a fake command's own errors, which the script under test shows

// TestMain runs the tests, or, under one of the pack's commands' names,
// stands for that command.
func TestMain(m *testing.M) {
	// Not os.Exit, which in a coverage run warns on standard error that it
	// has nowhere to write, and the pack fails on any word of tar's.
	if name := os.Getenv(fakeEnv); name != "" {
		syscall.Exit(packFake(name, os.Getenv(fakeDirEnv), os.Args[1:]))
	}
	if name, ok := carryFakeName(); ok {
		if dir, ok := carryStopWrapper(name); ok {
			syscall.Exit(carryStop(dir, name, os.Args[1:]))
		}
		dir := os.Getenv(fakeDirEnv)
		if dir == "" {
			fmt.Fprintf(fakeErr(), "%s: the carry's fake has no %s\n", name, fakeDirEnv)
			syscall.Exit(127)
		}
		syscall.Exit(packFake("carry-"+name, dir, os.Args[1:]))
	}
	carryCalibration()
	m.Run()
}

// carryFakeName is the command that the test binary stands for when the
// carry's harness runs it by a link of that name (carrier.fakes), with no
// shell in between, as the carry runs them by the thousand. The binary's own
// path has its links resolved, as macOS gives the link's path where Linux
// gives the binary's.
func carryFakeName() (string, bool) {
	self, err := os.Executable()
	if err != nil || len(os.Args) == 0 {
		return "", false
	}
	if resolved, err := filepath.EvalSymlinks(self); err == nil {
		self = resolved
	}
	name := filepath.Base(os.Args[0])
	return name, name != filepath.Base(self)
}

// fakeMarks are the overlay attributes of each path that has any, by its
// path with every link above it resolved, and which of the paths, all
// empty files, are whiteouts.
type fakeMarks struct {
	Attrs     map[string]map[string]string
	Whiteouts map[string]bool
}

// whole is p with every link above its last part resolved.
func whole(p string) string {
	if at, err := filepath.Abs(p); err == nil {
		p = at
	}
	d, err := filepath.EvalSymlinks(filepath.Dir(p))
	if err != nil {
		return filepath.Clean(p)
	}
	return filepath.Join(d, filepath.Base(p))
}

func readMarks(dir string) fakeMarks {
	m := fakeMarks{map[string]map[string]string{}, map[string]bool{}}
	b, err := os.ReadFile(filepath.Join(dir, "marks")) //nolint:gosec // G304: the harness's own file
	if err == nil {
		err = json.Unmarshal(b, &m)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		panic(err)
	}
	return m
}

// write puts the marks in place whole, as another command of the same
// pipeline can be reading them.
func (m fakeMarks) write(dir string) {
	b, _ := json.Marshal(m) // strings and booleans, which always marshal
	f := filepath.Join(dir, "marks")
	next := f + "." + strconv.Itoa(os.Getpid())
	if err := errors.Join(os.WriteFile(next, b, 0o600), os.Rename(next, f)); err != nil {
		panic(err)
	}
}

// set gives p an attribute.
func (m fakeMarks) set(p, name, value string) {
	p = whole(p)
	if m.Attrs[p] == nil {
		m.Attrs[p] = map[string]string{}
	}
	m.Attrs[p][name] = value
}

// prune drops the marks of paths that are gone, so a new file at one's
// path has none.
func (m fakeMarks) prune() {
	gone := func(p string) bool {
		_, err := os.Lstat(p)
		return err != nil
	}
	maps.DeleteFunc(m.Attrs, func(p string, _ map[string]string) bool { return gone(p) })
	maps.DeleteFunc(m.Whiteouts, func(p string, _ bool) bool { return gone(p) })
}

// remove deletes a tree, its marks with it.
func (m fakeMarks) remove(at string) error {
	at = whole(at)
	in := func(p string) bool { return p == at || strings.HasPrefix(p, at+"/") }
	maps.DeleteFunc(m.Attrs, func(p string, _ map[string]string) bool { return in(p) })
	maps.DeleteFunc(m.Whiteouts, func(p string, _ bool) bool { return in(p) })
	return os.RemoveAll(at)
}

// move renames a tree, its marks with it, in the place of any at to.
func (m fakeMarks) move(from, to string) error {
	if err := os.RemoveAll(to); err != nil {
		return err
	}
	m.prune()
	from, to = whole(from), whole(to)
	if err := os.Rename(from, to); err != nil {
		return err
	}
	for p, a := range maps.Clone(m.Attrs) {
		if p == from || strings.HasPrefix(p, from+"/") {
			delete(m.Attrs, p)
			m.Attrs[to+p[len(from):]] = a
		}
	}
	for p := range maps.Clone(m.Whiteouts) {
		if strings.HasPrefix(p, from+"/") {
			delete(m.Whiteouts, p)
			m.Whiteouts[to+p[len(from):]] = true
		}
	}
	return nil
}

// copyPath copies one path, a folder without what's in it, with its
// mode, time and marks. links holds where each file with more than one
// name went.
func (m fakeMarks) copyPath(from, to string, links map[uint64]string) error {
	fi, err := os.Lstat(from)
	if err != nil {
		return err
	}
	if cur, err := os.Lstat(to); err == nil && (!cur.IsDir() || !fi.IsDir()) {
		// tar takes an empty folder out of a file's way, and no other.
		if in, err := os.ReadDir(to); cur.IsDir() && (err != nil || len(in) > 0) {
			return fmt.Errorf("tar: %s: Cannot open: File exists", to)
		}
		if err := os.RemoveAll(to); err != nil {
			return err
		}
		delete(m.Attrs, whole(to))
		delete(m.Whiteouts, whole(to))
	}
	st, _ := fi.Sys().(*syscall.Stat_t)
	switch {
	case fi.IsDir():
		if err := os.Mkdir(to, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
	case fi.Mode()&fs.ModeSymlink != 0:
		t, err := os.Readlink(from)
		if err != nil {
			return err
		}
		return errors.Join(os.Symlink(t, to), m.copyMarks(from, to))
	case fi.Mode()&fs.ModeNamedPipe != 0:
		if err := syscall.Mkfifo(to, 0o600); err != nil {
			return err
		}
	default:
		if first := links[st.Ino]; first != "" {
			return os.Link(first, to)
		}
		if st.Nlink > 1 {
			links[st.Ino] = to
		}
		b, err := os.ReadFile(from) //nolint:gosec // G304: the harness's own tree
		if err != nil {
			return err
		}
		if err := os.WriteFile(to, b, 0o600); err != nil {
			return err
		}
	}
	return errors.Join(os.Chmod(to, fi.Mode()), os.Chtimes(to, fi.ModTime(), fi.ModTime()), m.copyMarks(from, to))
}

func (m fakeMarks) copyMarks(from, to string) error {
	if a := m.Attrs[whole(from)]; a != nil {
		m.Attrs[whole(to)] = maps.Clone(a)
	}
	if m.Whiteouts[whole(from)] {
		m.Whiteouts[whole(to)] = true
	}
	return nil
}

// tree is every path under dir, dir itself as ".", a folder before what's
// in it.
func tree(dir string) ([]string, error) {
	var out []string
	err := filepath.WalkDir(dir+"/", func(p string, _ fs.DirEntry, err error) error {
		rel, _ := filepath.Rel(dir, p)
		out = append(out, rel)
		return err
	})
	return out, err
}

// copyAll copies names, paths in from, into to, and then gives the
// folders their times, which what went into them changed.
func (m fakeMarks) copyAll(from, to string, names []string) error {
	links := map[uint64]string{}
	for _, n := range names {
		if err := m.copyPath(filepath.Join(from, n), filepath.Join(to, n), links); err != nil {
			return err
		}
	}
	for _, n := range names {
		if fi, err := os.Lstat(filepath.Join(from, n)); err == nil && fi.IsDir() {
			if err := os.Chtimes(filepath.Join(to, n), fi.ModTime(), fi.ModTime()); err != nil {
				return err
			}
		}
	}
	return nil
}

// fakeArchive is the fake tar's: what to copy, and from where.
type fakeArchive struct {
	From  string
	Names []string
	Root  bool // everything is root's: --owner=0 --group=0
}

// ownerMark is a path's owner among its marks, as chown would set it,
// which only stat shows: everything without one is root's.
const ownerMark = "!owner"

// charDevMark is among the marks of a file that stands for a character
// device that isn't a whiteout, as /dev/null's 1:3.
const charDevMark = "!device"

// fakeStat prints each path's fields in format, the few that the pack
// asks for.
func fakeStat(m fakeMarks, format string, paths []string) error {
	for _, p := range paths {
		fi, err := os.Lstat(p)
		if err != nil {
			return err
		}
		st, _ := fi.Sys().(*syscall.Stat_t)
		dev := "1:3"
		if m.Whiteouts[whole(p)] {
			dev = "0:0"
		}
		owner := m.Attrs[whole(p)][ownerMark]
		if owner == "" {
			owner = "0:0"
		}
		fmt.Fprintln(fakeOut(), strings.NewReplacer("%f", fmt.Sprintf("%x", st.Mode), "%a", strconv.FormatUint(uint64(st.Mode)&0o7777, 8),
			"%u:%g", owner, "%t:%T", dev, "%d", "1", "%s", strconv.FormatInt(fi.Size(), 10), "%Y", strconv.FormatInt(fi.ModTime().Unix(), 10)).Replace(format))
	}
	return nil
}

// fakeFind is this machine's find, for which a whiteout is a file: -type
// c is turned into a list of them.
func fakeFind(m fakeMarks, dir string, args []string) error {
	if b, err := os.ReadFile(filepath.Join(dir, "find.fails")); err == nil && strings.Contains(strings.Join(args, " "), string(b)) { //nolint:gosec // G304: the harness's own file
		fmt.Fprint(fakeOut(), "./etc\x00") // it fails partway, having printed some of its list
		return errors.New("find: ./etc: Input/output error")
	}
	var starts, out []string
	for _, a := range args[1:] {
		if strings.HasPrefix(a, "-") || a == "(" || a == "!" {
			break
		}
		starts = append(starts, a)
	}
	for i := 0; i < len(args); i++ {
		if args[i] != "-type" || args[i+1] != "c" {
			out = append(out, args[i])
			continue
		}
		i++
		out = append(out, "(", "-name", "")
		for _, s := range starts {
			at, err := filepath.Abs(s)
			if err != nil {
				return err
			}
			if at, err = filepath.EvalSymlinks(at); err != nil {
				return err
			}
			devices := slices.Collect(maps.Keys(m.Whiteouts))
			for p, a := range m.Attrs {
				if a[charDevMark] != "" {
					devices = append(devices, p)
				}
			}
			for _, w := range devices {
				if rel, ok := strings.CutPrefix(w, at+"/"); ok {
					out = append(out, "-o", "-path", s+"/"+rel)
				}
			}
		}
		out = append(out, ")")
	}
	return run(nil, "/usr/bin/find", out...)
}

// run runs a real command as a fake's own.
func run(stdin io.Reader, name string, args ...string) error {
	cmd := exec.Command(name, args...) //nolint:gosec,noctx // G204: a fake stands for one command, and ends with it
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, fakeOut(), fakeErr()
	if stdin == nil {
		cmd.Stdin = os.Stdin
	}
	return cmd.Run()
}

// overlay makes to the tree that overlayfs shows of the folder top over
// those of under, the upper ones first: whiteouts and opaque folders hide what's below, and
// redirects give a folder the contents of another path below.
func (m fakeMarks) overlay(to, top string, under ...string) error {
	if len(under) > 0 {
		if err := m.overlay(to, under[0], under[1:]...); err != nil {
			return err
		}
	} else if err := os.MkdirAll(to, 0o700); err != nil {
		return err
	}
	names, err := tree(top)
	if err != nil {
		return err
	}
	below := to + ".below"
	if err := m.move(to, below); err != nil {
		return err
	}
	all, err := tree(below)
	if err != nil {
		return err
	}
	if err := m.copyAll(below, to, all); err != nil {
		return err
	}
	for _, n := range names {
		from, at := filepath.Join(top, n), filepath.Join(to, n)
		a := m.Attrs[whole(from)]
		fi, err := os.Lstat(from)
		if err != nil {
			return err
		}
		if !fi.IsDir() || a["trusted.overlay.opaque"] != "" || a["trusted.overlay.redirect"] != "" {
			if err := m.remove(at); err != nil {
				return err
			}
		}
		if m.Whiteouts[whole(from)] {
			continue
		}
		if r := a["trusted.overlay.redirect"]; r != "" {
			moved, err := tree(below + r)
			if err != nil {
				return err
			}
			if err := m.copyAll(below+r, at, moved); err != nil {
				return err
			}
		}
		if err := m.copyPath(from, at, map[uint64]string{}); err != nil {
			return err
		}
		// The overlay shows none of its own marks, and one that's escaped, as
		// an overlay in an overlay has, without its escape.
		shown := map[string]string{}
		for name, v := range m.Attrs[whole(at)] {
			if in, ok := strings.CutPrefix(name, "trusted.overlay.overlay."); ok {
				shown["trusted.overlay."+in] = v
			} else if !strings.HasPrefix(name, "trusted.overlay.") {
				shown[name] = v
			}
		}
		if delete(m.Attrs, whole(at)); len(shown) > 0 {
			m.Attrs[whole(at)] = shown
		}
	}
	// Each folder has the top one's time, which what went into it changed.
	for _, n := range names {
		if fi, err := os.Lstat(filepath.Join(top, n)); err == nil && fi.IsDir() {
			if err := os.Chtimes(filepath.Join(to, n), fi.ModTime(), fi.ModTime()); err != nil {
				return err
			}
		}
	}
	return m.remove(below)
}

// fakeMount puts a link to what's mounted in its target's place: the
// disk's tree, a bind's source, an image's tree or an overlay of folders.
func fakeMount(m fakeMarks, args []string) error {
	src, to := args[len(args)-2], args[len(args)-1]
	switch {
	case slices.Contains(args, "ext4"), slices.Contains(args, "erofs"):
		src += ".tree"
	case slices.Contains(args, "overlay"):
		src = to + ".overlay"
		if err := os.RemoveAll(src); err != nil {
			return err
		}
		m.prune()
		for _, o := range strings.Split(args[slices.Index(args, "-o")+1], ",") {
			if l, ok := strings.CutPrefix(o, "lowerdir="); ok {
				top, under, _ := strings.Cut(l, ":")
				if err := m.overlay(src, top, strings.FieldsFunc(under, func(r rune) bool { return r == ':' })...); err != nil {
					return err
				}
			}
		}
	}
	src, err := filepath.EvalSymlinks(src)
	if err != nil {
		return err
	}
	if err := os.Remove(to); err != nil {
		return err
	}
	return os.Symlink(src, to)
}

// fakeMkfs makes the image a file that names its options and a tree
// beside it, with the mark that mkfs.erofs gives each folder that
// directly holds a whiteout, but with mkfs.unmarked.
func fakeMkfs(m fakeMarks, dir string, args []string) error {
	img, stage := args[len(args)-2], args[len(args)-1]
	if _, err := os.Stat(filepath.Join(dir, "mkfs.fails")); err == nil {
		return errors.New("<E> erofs: no space left")
	}
	names, err := tree(stage)
	if err != nil {
		return err
	}
	if err := os.Mkdir(img+".tree", 0o700); err != nil {
		return err
	}
	if err := m.copyAll(stage, img+".tree", names); err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(dir, "mkfs.unmarked")); err != nil {
		for w := range m.Whiteouts {
			if strings.HasPrefix(w, whole(img)+".tree/") {
				m.set(filepath.Dir(w), "trusted.overlay.origin", "")
			}
		}
	}
	// A mark that a test has this mkfs.erofs add: a path, a name and a value.
	if b, err := os.ReadFile(filepath.Join(dir, "mkfs.marks")); err == nil { //nolint:gosec // G304: the harness's own file
		f := strings.Fields(string(b))
		m.set(filepath.Join(img+".tree", f[0]), f[1], strings.Join(f[2:], " "))
	}
	// The image's bytes: its options, and every path with what's in it.
	out := fmt.Appendf(nil, "IMAGE %s epoch=%s\n", strings.Join(args[:len(args)-2], " "), os.Getenv("SOURCE_DATE_EPOCH"))
	for _, n := range names {
		p := filepath.Join(stage, n)
		fi, err := os.Lstat(p)
		if err != nil {
			return err
		}
		var b []byte
		if fi.Mode().IsRegular() {
			if b, err = os.ReadFile(p); err != nil { //nolint:gosec // G304: the harness's own tree
				return err
			}
		}
		t, _ := os.Readlink(p)
		at := fi.ModTime().Unix()
		if fi.Mode()&fs.ModeSymlink != 0 {
			at = 0 // the harness's touch leaves a link's
		}
		out = fmt.Appendf(out, "%q %v %d %q %q %v\n", n, fi.Mode(), at, b, t, m.Attrs[whole(p)])
	}
	return os.WriteFile(img, out, 0o600)
}

// fakeUnit is systemd-run: it keeps the script it got and runs it with
// base's tools alone, as the unit's properties and env -i have it.
func fakeUnit(dir string) error {
	script, err := io.ReadAll(os.Stdin)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "unit.sh"), script, 0o600); err != nil {
		return err
	}
	tools := filepath.Join(dir, "root/usr/bin")
	cmd := exec.Command(filepath.Join(tools, "bash"), "-s") //nolint:gosec,noctx // G204: the harness's own bash; the step waits for it
	cmd.Env = []string{"PATH=" + tools, "LC_ALL=C"}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(script), fakeOut(), fakeErr()
	return cmd.Run()
}

// fakeComm is comm -23, NUL-ended with -z.
func fakeComm(args []string) error {
	sep := "\n"
	if slices.Contains(args, "-z") {
		sep = "\x00"
	}
	lines := func(f string) ([]string, error) {
		var b []byte
		var err error
		if f == "-" {
			b, err = io.ReadAll(os.Stdin)
		} else {
			b, err = os.ReadFile(f) //nolint:gosec // G304: the harness's own file
		}
		return strings.SplitAfter(string(b), sep), err
	}
	a, err := lines(args[len(args)-2])
	if err != nil {
		return err
	}
	b, err := lines(args[len(args)-1])
	if err != nil {
		return err
	}
	for _, l := range a {
		if l != "" && !slices.Contains(b, l) {
			fmt.Fprint(fakeOut(), l)
		}
	}
	return nil
}

// fakeEtcList is GNU find's -printf '%y %m %U:%G %p\0%l\0' of what's in
// this folder, everything root's.
func fakeEtcList() error {
	names, err := tree(".")
	if err != nil {
		return err
	}
	for _, n := range names[1:] {
		fi, err := os.Lstat(n)
		if err != nil {
			return err
		}
		kind, mode, to := "f", fi.Mode().Perm(), ""
		switch {
		case fi.IsDir():
			kind = "d"
		case fi.Mode()&fs.ModeSymlink != 0:
			kind, mode = "l", 0o777 // a link's on Linux
			if to, err = os.Readlink(n); err != nil {
				return err
			}
		}
		fmt.Fprintf(fakeOut(), "%s %o 0:0 ./%s\x00%s\x00", kind, mode, n, to)
	}
	return nil
}

// fakeSums is sha256sum -z -- FILE….
func fakeSums(args []string) error {
	if !slices.Equal(args[:2], []string{"-z", "--"}) {
		return fmt.Errorf("sha256sum: %v", args)
	}
	for _, f := range args[2:] {
		b, err := os.ReadFile(f) //nolint:gosec // G304: the harness's own file
		if err != nil {
			return err
		}
		fmt.Fprintf(fakeOut(), "%x  %s\x00", sha256.Sum256(b), f)
	}
	return nil
}

// fakeTar is GNU tar's two sides of a copy, its marks with it.
func fakeTar(m fakeMarks, dir string, args []string) error {
	// Without any of these, the real one loses an attribute, an ACL, an
	// owner or a hole, or copies what the list leaves out, and exits 0.
	need := []string{"--xattrs", "--acls", "--numeric-owner", "--sparse", "--null", "--no-recursion"}
	if args[0] == "-x" {
		need = []string{"--xattrs", "--xattrs-include=*", "--acls", "--numeric-owner", "--warning=no-timestamp"}
	}
	for _, o := range need {
		if !slices.Contains(args, o) {
			return fmt.Errorf("tar: no %s", o)
		}
	}
	at := args[slices.Index(args, "-C")+1]
	if args[0] == "-c" {
		// An overlay's files can share an inode number, and it'd link them.
		if b := filepath.Base(at); (b == "view" || b == "pack-lowers") && !slices.Contains(args, "--hard-dereference") {
			return errors.New("tar: no --hard-dereference")
		}
		b, err := os.ReadFile(args[slices.Index(args, "-T")+1])
		if err != nil {
			return err
		}
		names := strings.Split(strings.TrimSuffix(string(b), "\x00"), "\x00")
		if len(b) == 0 {
			names = nil
		}
		// The real one gives a folder its time as it leaves it, so a list
		// that comes back to one changes that time.
		listed, in := map[string]bool{}, ""
		for _, n := range names {
			if d := filepath.Dir(n); listed[d] && in != d && !strings.HasPrefix(in, d+"/") && d != "." {
				return fmt.Errorf("tar: %q is listed after its folder was left", n)
			}
			listed[filepath.Clean(n)], in = true, filepath.Clean(n)
		}
		return gob.NewEncoder(fakeOut()).Encode(fakeArchive{at, names, slices.Contains(args, "--owner=0") && slices.Contains(args, "--group=0")})
	}
	var a fakeArchive
	if err := gob.NewDecoder(os.Stdin).Decode(&a); err != nil {
		return err
	}
	if err := m.copyAll(a.From, at, a.Names); err != nil {
		return err
	}
	for _, n := range a.Names {
		p := filepath.Join(at, n)
		if a.Root {
			delete(m.Attrs[whole(p)], ownerMark)
		}
		// Linux's mkdir gives a folder the set-group-ID bit of the one it's
		// in, and tar doesn't take it off.
		in, err := os.Stat(filepath.Dir(p))
		if err != nil {
			return err
		}
		if fi, err := os.Lstat(p); err == nil && fi.IsDir() && n != "." && in.Mode()&fs.ModeSetgid != 0 {
			if err := os.Chmod(p, fi.Mode()|fs.ModeSetgid); err != nil {
				return err
			}
		}
	}
	// What a test has tar say as it extracts, exiting 0 as GNU tar does.
	says, _ := os.ReadFile(filepath.Join(dir, "tar.says")) //nolint:gosec // G304: the harness's own file
	_, err := fakeErr().Write(says)
	return err
}

// fakeTouch is touch -h with -d @SECONDS or -r FILE, but for links, whose
// times this machine may not be able to set.
func fakeTouch(args []string) error {
	var at time.Time
	if s, ok := strings.CutPrefix(args[2], "@"); ok {
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return err
		}
		at = time.Unix(n, 0)
	} else {
		fi, err := os.Stat(args[2])
		if err != nil {
			return err
		}
		at = fi.ModTime()
	}
	for _, p := range args[4:] {
		if fi, err := os.Lstat(p); err != nil {
			return err
		} else if fi.Mode()&fs.ModeSymlink != 0 {
			continue
		}
		if err := os.Chtimes(p, at, at); err != nil {
			return err
		}
	}
	return nil
}

// fakeAttr is getfattr and setfattr.
func fakeAttr(m fakeMarks, dir, name string, args []string) error {
	p := args[len(args)-1]
	a := m.Attrs[whole(p)]
	if b, err := os.ReadFile(filepath.Join(dir, name+".fails")); err == nil { //nolint:gosec // G304: the harness's own file
		for _, p := range args {
			if strings.HasSuffix(p, string(b)) {
				return fmt.Errorf("%s: %s: Operation not permitted", name, p)
			}
		}
	}
	switch {
	case name == "setfattr" && slices.Contains(args, "-x"):
		x := args[slices.Index(args, "-x")+1]
		if _, ok := a[x]; !ok {
			return fmt.Errorf("setfattr: %s: No such attribute", p)
		}
		delete(a, x)
	case name == "setfattr":
		m.set(p, args[slices.Index(args, "-n")+1], args[slices.Index(args, "-v")+1])
	case slices.Contains(args, "-n"):
		x := args[slices.Index(args, "-n")+1]
		v, ok := a[x]
		if !ok {
			return fmt.Errorf("%s: %s: No such attribute", p, x)
		}
		if slices.Contains(args, "--only-values") {
			fmt.Fprint(fakeOut(), v)
		} else {
			fmt.Fprintf(fakeOut(), "# file: %s\n%s=%q\n\n", p, x, v)
		}
	default:
		return showAttrs(m, args)
	}
	return nil
}

// showAttrs is getfattr of every attribute whose name args' -m matches,
// with its value with -d, of a path, or with -R of each tree's every one.
func showAttrs(m fakeMarks, args []string) error {
	want := args[slices.Index(args, "-m")+1]
	if want == "-" {
		want = ""
	}
	re, err := regexp.Compile(want)
	if err != nil {
		return err
	}
	for _, p := range args[slices.Index(args, "--")+1:] {
		paths := []string{"."}
		if slices.Contains(args, "-R") {
			if paths, err = tree(p); err != nil {
				return err
			}
		}
		for _, n := range paths {
			at := filepath.Join(p, n)
			a := m.Attrs[whole(at)]
			var out strings.Builder
			for _, name := range slices.Sorted(maps.Keys(a)) {
				if name == ownerMark || name == charDevMark || !re.MatchString(name) {
					continue
				}
				out.WriteString(name)
				if slices.Contains(args, "-d") {
					fmt.Fprintf(&out, "=0x%x", a[name])
				}
				out.WriteByte('\n')
			}
			if out.Len() > 0 {
				fmt.Fprintf(fakeOut(), "# file: %s\n%s\n", strings.ReplaceAll(at, "\n", `\012`), out.String())
			}
		}
	}
	return nil
}

// fakeStop is systemctl stop: the units go from $T/units, but for those
// $T/stubborn names, and what $T/starts holds is started.
func fakeStop(dir string, units []string) error {
	b, err := os.ReadFile(filepath.Join(dir, "units")) //nolint:gosec // G304: the harness's own file
	if err != nil {
		return err
	}
	stubborn, _ := os.ReadFile(filepath.Join(dir, "stubborn")) //nolint:gosec // G304: the harness's own file
	var left strings.Builder
	for l := range strings.Lines(string(b)) {
		if u := strings.Fields(l)[0]; !slices.Contains(units, u) || strings.Contains(string(stubborn), u) {
			left.WriteString(l)
		}
	}
	starts := filepath.Join(dir, "starts")
	more, _ := os.ReadFile(starts) //nolint:gosec // G304: the harness's own file
	_ = os.Remove(starts)
	return os.WriteFile(filepath.Join(dir, "units"), append([]byte(left.String()), more...), 0o600)
}

// packFake runs the command called name, of the harness in dir, and
// returns its exit code.
func packFake(name, dir string, args []string) int {
	m := readMarks(dir)
	var err error
	changed := false
	// A command that a test has fail: its name, and what its last argument ends with.
	if b, err := os.ReadFile(filepath.Join(dir, "fails")); err == nil { //nolint:gosec // G304: the harness's own file
		if cmd, end, _ := strings.Cut(string(b), " "); cmd == name && strings.HasSuffix(args[len(args)-1], end) {
			fmt.Fprintf(fakeErr(), "%s: it fails\n", name)
			return 1
		}
	}
	switch name {
	case "tar":
		err, changed = fakeTar(m, dir, args), args[0] == "-x"
	case "find":
		err = fakeFind(m, dir, args)
	case "stat":
		err = fakeStat(m, args[1], args[3:])
	case "getfattr", "setfattr":
		err, changed = fakeAttr(m, dir, name, args), name == "setfattr"
	case "mount":
		err, changed = fakeMount(m, args), true
	case "umount":
		err = errors.Join(os.Remove(args[0]), os.Mkdir(args[0], 0o700))
	case "mkfs.erofs":
		err, changed = fakeMkfs(m, dir, args), true
	case "systemd-run":
		err = fakeUnit(dir)
		// As one that lost the system's bus, it says 0 of any unit.
		if _, lost := os.Stat(filepath.Join(dir, "bus.lost")); lost == nil {
			fmt.Fprintln(fakeErr(), "Failed to re-add reference to unit: Transport endpoint is not connected")
			return 0
		}
	case "systemctl":
		err = fakeStop(dir, args[2:])
	case "du":
		// A block for each path, as an ext4 file of any size up to one takes.
		var names []string
		names, err = tree(args[len(args)-1])
		if !slices.Equal(args[:len(args)-1], []string{"-s", "-B1", "--"}) {
			err = fmt.Errorf("du: not the size in bytes on the disk: %v", args)
		}
		fmt.Fprintf(fakeOut(), "%d\t%s\n", 4096*len(names), args[len(args)-1])
	case "comm":
		err = fakeComm(args)
	case "etc-list":
		err = fakeEtcList()
	case "sums":
		err = fakeSums(args)
	case "touch":
		err = fakeTouch(args)
	case "rm":
		err, changed = run(nil, "/bin/rm", args...), true
		m.prune()
	case "losetup":
		// The image's own path stands for its loop device. As that goes,
		// the tree is kept for the test, which the pack would delete.
		if args[0] != "-d" {
			fmt.Fprintln(fakeOut(), args[len(args)-1])
			break
		}
		err, changed = m.move(args[1]+".tree", filepath.Join(dir, "image.tree")), true
	case "date":
		var at time.Time
		at, err = time.Parse("2006-01-02 15:04:05", args[2])
		fmt.Fprintln(fakeOut(), at.Unix())
	case "sha256sum":
		h := sha256.New()
		_, err = io.Copy(h, os.Stdin)
		fmt.Fprintf(fakeOut(), "%x  -\n", h.Sum(nil))
	default:
		err, changed = carryFake(m, dir, name, args)
	}
	if changed && err == nil {
		m.write(dir)
	}
	if e, ok := errors.AsType[*exec.ExitError](err); ok {
		return e.ExitCode()
	}
	if err != nil {
		fmt.Fprintln(fakeErr(), err)
		return 1
	}
	return 0
}
