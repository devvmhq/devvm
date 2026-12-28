package assets

import (
	"archive/tar"
	"bufio"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/skiptest"
)

// A stop collection runs a whole carry with the test binary on the PATH as
// each command that a stop comes before: it copies the VM, then executes
// the command, which carryStopsBehind holds, so each stop starts one
// process more than the command itself, not a shell and six commands.

// carryStopsEnv names the harness's folder while its stops are collected,
// which makes the test binary on the PATH as one of the wrapped commands the
// stop wrapper (carryStopWrapper).
const carryStopsEnv = "DEVVM_CARRY_STOPS"

// carryStopsBehind, in the harness's folder, holds the commands that the
// stop wrapper stands before, each by its name.
const carryStopsBehind = "behind"

// stopsFirst, in the harness's folder, holds what each stop does after its
// copy and before its command, as sh's code run with the command's name as
// $0 and its arguments, and T and R the harness's folder and root.
const stopsFirst = "stops.first"

// stopsInThePlan, in the harness's folder, has stops also stop in the plan,
// before it's done.
const stopsInThePlan = "stops.in-the-plan"

// stopsInWrites, in the harness's folder, has stops also stop as a file of the
// VM's is written through a redirect.
const stopsInWrites = "stops.in-writes"

// The folders that a stop's copy has.
const carryTops = "etc opt usr var home root"

// stopWrapped are the commands that a stop comes before: what changes a VM's
// files, and sync, which the script calls after it writes one of its own
// marks.
func stopWrapped() []string {
	return []string{"mv", "rm", "mkdir", "cp", "chown", "chmod", "setfattr", "ln", "touch", "sync", "tar", "apt-get", "apt-mark", "dpkg"}
}

// stopWriters are the commands that a stop comes before, with
// stopsInWrites, when they write a file of the VM's through a redirect,
// which has emptied it or is to add to it: on Linux, where /proc says where
// the standard output goes.
func stopWriters() []string { return []string{"cat", "awk", "tr", "paste"} }

// carryStopWrapper says whether the test binary, run as name, is the stop
// wrapper, and returns the harness's folder: only while carryStopsEnv names
// one, as a command found on the PATH, whose name has no slash, and as one
// of the wrapped commands. Started by a path with a slash, as the wrapper
// executes the command, or without the variable, it's the fake it always is.
func carryStopWrapper(name string) (string, bool) {
	dir := os.Getenv(carryStopsEnv)
	if dir == "" || strings.Contains(os.Args[0], "/") {
		return "", false
	}
	if slices.Contains(stopWrapped(), name) {
		return dir, true
	}
	if _, err := os.Stat(filepath.Join(dir, stopsInWrites)); err == nil && slices.Contains(stopWriters(), name) {
		return dir, true
	}
	return "", false
}

// carryStop is the stop wrapper as name, with args: before a command that
// a stop comes before, it copies the VM (carryStopSnapshot) and does what
// stopsFirst says, then executes the command from carryStopsBehind, by that
// path. It returns only when that fails.
func carryStop(dir, name string, args []string) int {
	root := filepath.Join(dir, "root")
	line := name + " " + strings.Join(args, " ") // as sh's "${0##*/} $*"
	if stopsBefore(dir, root, name, line) {
		if err := carryStopSnapshot(dir, root, line); err != nil {
			fmt.Fprintf(fakeErr(), "%s: the stop's copy: %v\n", name, err)
			return 1
		}
		if first, err := os.ReadFile(filepath.Join(dir, stopsFirst)); err == nil { //nolint:gosec // G304: the harness's own file
			cmd := exec.Command("/bin/sh", append([]string{"-c", string(first), name}, args...)...) //nolint:gosec,noctx // G204: the test's own code; the wrapper ends with its command
			cmd.Env = append(os.Environ(), "T="+dir, "R="+root)
			cmd.Stdout, cmd.Stderr = fakeOut(), fakeErr()
			_ = cmd.Run() // what the test does before the command, as a line of a shell's that went on whatever it exited with
		}
	}
	behind := filepath.Join(dir, carryStopsBehind, name)
	err := syscall.Exec(behind, append([]string{behind}, args...), os.Environ()) //nolint:gosec // G204: the command that the harness moved behind its stop
	fmt.Fprintf(fakeErr(), "%s: %v\n", name, err)
	return 127
}

// stopsBefore says whether a stop comes before the command name, whose name
// and arguments are line: after the plan, or in it with stopsInThePlan, but
// for what reads alone, and for a writer only when its output is a file of
// the VM's outside the carry's own lists.
func stopsBefore(dir, root, name, line string) bool {
	if slices.Contains(stopWriters(), name) {
		o, err := os.Readlink("/proc/self/fd/1")
		if err != nil || o == "" || strings.HasPrefix(o, root+"/"+carryMove+"/carry/tmp/") || !strings.HasPrefix(o, root+"/") {
			return false
		}
	} else if strings.HasPrefix(line, "tar -c") || strings.Contains(line, "--compare-versions") || strings.Contains(line, " -s install ") ||
		strings.Contains(line, "--print-uris") || strings.HasSuffix(line, "--print-architecture") {
		return false
	}
	_, errPlanned := os.Stat(filepath.Join(root, carryMove, "carry/planned"))
	_, errPlan := os.Stat(filepath.Join(dir, stopsInThePlan))
	return errPlanned == nil || errPlan == nil
}

// carryStopSnapshot makes a stop's copy in the harness's snaps folder: it
// claims the stop's number N by making N.command, which holds line, then
// writes the VM's carryTops to N.tar and the fakes' marks to N.marks.
func carryStopSnapshot(dir, root, line string) error {
	snaps := filepath.Join(dir, "snaps")
	in, err := os.ReadDir(snaps)
	if err != nil {
		return err
	}
	n := 0
	for _, e := range in {
		if strings.HasSuffix(e.Name(), ".command") {
			n++
		}
	}
	for ; ; n++ {
		f, err := os.OpenFile(filepath.Join(snaps, strconv.Itoa(n)+".command"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // G304: the harness's own folder
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return err
		}
		_, err = f.WriteString(line + "\n")
		if err = errors.Join(err, f.Close()); err != nil {
			return err
		}
		break
	}
	at := filepath.Join(snaps, strconv.Itoa(n))
	if err := writeSnapshot(root, at+".tar"); err != nil {
		return err
	}
	return copyMarks(dir, at)
}

// copyMarks copies the fakes' marks, when there are any, to at.marks.
func copyMarks(dir, at string) error {
	b, err := os.ReadFile(filepath.Join(dir, "marks")) //nolint:gosec // G304: the harness's own file
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return writeFresh(at+".marks", b)
}

// writeFresh writes a file that isn't there yet.
func writeFresh(p string, b []byte) error {
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // G304: the harness's own file
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	return errors.Join(err, f.Close())
}

// writeSnapshot writes root's carryTops to the archive file, as GNU tar
// -cf does in its default format: each folder before what's in it, a
// file's other names as hard links to its first, no socket, and each time
// to the second with neither the time that a file was read nor the time
// that it last changed, which GNU's format doesn't keep either, so that two
// copies of one tree are the same in every byte whatever read or touched it
// in between. A path that goes while it's read is left out, as tar warns of
// it and goes on.
func writeSnapshot(root, file string) error {
	f, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // G304: the harness's own file
	if err != nil {
		return err
	}
	b := bufio.NewWriter(f)
	w := tar.NewWriter(b)
	var firsts []firstName
	for _, top := range strings.Fields(carryTops) {
		err = errors.Join(err, filepath.WalkDir(filepath.Join(root, top), func(p string, _ fs.DirEntry, err error) error {
			if err != nil {
				return nil //nolint:nilerr // a path that went as it was read, which tar leaves out
			}
			return writeEntry(w, root, p, &firsts)
		}))
	}
	return errors.Join(err, w.Close(), b.Flush(), f.Close())
}

// firstName is a file with several names, and the first that an archive has.
type firstName struct {
	fi   fs.FileInfo
	name string
}

// writeEntry adds the path p below root to w, a hard link to the first name
// of its file in firsts when it has one there, and adds it there otherwise.
func writeEntry(w *tar.Writer, root, p string, firsts *[]firstName) error {
	fi, err := os.Lstat(p)
	if err != nil || fi.Mode()&fs.ModeSocket != 0 {
		return nil //nolint:nilerr // gone as it was read, or a socket, which tar leaves out
	}
	link := ""
	if fi.Mode()&fs.ModeSymlink != 0 {
		if link, err = os.Readlink(p); err != nil {
			return nil //nolint:nilerr // gone as it was read
		}
	}
	h, err := tar.FileInfoHeader(fi, link)
	if err != nil {
		return err
	}
	rel, _ := filepath.Rel(root, p) // p is below root
	h.Name, h.Format = rel, tar.FormatGNU
	if fi.IsDir() {
		h.Name += "/"
	}
	h.ModTime, h.AccessTime, h.ChangeTime = h.ModTime.Truncate(time.Second), time.Time{}, time.Time{}
	var body []byte
	if h.Typeflag == tar.TypeReg {
		if st, ok := fi.Sys().(*syscall.Stat_t); ok && st.Nlink > 1 {
			if i := slices.IndexFunc(*firsts, func(f firstName) bool { return os.SameFile(f.fi, fi) }); i >= 0 {
				h.Typeflag, h.Linkname, h.Size = tar.TypeLink, (*firsts)[i].name, 0
			} else {
				*firsts = append(*firsts, firstName{fi, h.Name})
			}
		}
		if h.Typeflag == tar.TypeReg {
			if body, err = os.ReadFile(p); err != nil { //nolint:gosec // G304: the harness's own root
				return nil //nolint:nilerr // gone as it was read
			}
			h.Size = int64(len(body))
		}
	}
	if err := w.WriteHeader(h); err != nil {
		return err
	}
	_, err = w.Write(body)
	return err
}

// stops runs a whole carry and returns a copy of the VM as it was before
// each command that changes something, once the plan is done, in the order
// that the run came to them, and what puts one back. Stops whose copies are
// the same are one (distinctStops). first is what each such command does
// before it runs. It returns every stop: u.each goes on from those of the
// parts that this run has.
func (c *carrier) stops(t *testing.T, u *stopUnits, first string) (stops []string, restore func(stop string)) {
	t.Helper()
	return stopsLeast(t, u, c, first, 20)
}

// stopsLeast is stops, for a carry that stops least times at the least: one
// that goes on from a stop can have few commands left. It logs the stop
// test's group line. more are the carry's arguments after user=.
func stopsLeast(t *testing.T, u *stopUnits, c *carrier, first string, least int, more ...string) (stops []string, restore func(stop string)) {
	t.Helper()
	u.stopTest(t)
	start := time.Now()
	stops, restore = stopsOf(t, u, c, first, least, more...)
	t.Logf("%d distinct stops, which took %s to collect", len(stops), time.Since(start))
	u.collected(t, unitStop)
	return stops, restore
}

// then is the stops of a run that goes on from one of u's, for a case whose
// line matters only where such a run stops too: c is a fresh carrier of the
// same VM, which the stop is put back in (mxRestore) and the test has done
// what it does before that run. The run's stops are its own collection,
// told apart as every collection's are (distinctStops), with first and more
// as stopsLeast's, least the fewest it can make, and c's own stopsInThePlan
// and stopsInWrites, and digests are each distinct stop's; u's own stops
// keep their parts. It's called in the part of u's stop, as a collection in
// a part is that part's work: the part is still the unit, which weigh
// measures whole. Or it's called before u's own collection, for the runs
// that u's own stops go on from: those are u's setup, which its group pays
// for, as stopsLeast's group line counts from stopCase.
func (u *stopUnits) then(t *testing.T, c *carrier, first string, least int, more ...string) (stops []string, restore func(stop string), digests map[string]stopDigest) {
	t.Helper()
	u.stopTest(t)
	o := &stopUnits{name: t.Name(), run: u.run}
	stops, restore = stopsOf(t, o, c, first, least, more...)
	return stops, restore, o.digests
}

// stopsOf is stopsLeast for any of u's, a stop test's or the matrix's,
// without the group line.
func stopsOf(t *testing.T, u *stopUnits, c *carrier, first string, least int, more ...string) (stops []string, restore func(stop string)) {
	t.Helper()
	if u == nil {
		t.Fatal("a stop test's first line after t.Parallel() is u := stopCase(t), which this takes")
	}
	snaps := filepath.Join(c.dir, "snaps")
	must(t, os.Mkdir(snaps, 0o700))
	behind := filepath.Join(c.dir, carryStopsBehind)
	must(t, os.Mkdir(behind, 0o700))
	self, err := os.Executable()
	must(t, err)
	wrapped := stopWrapped()
	if _, err := os.Stat(filepath.Join(c.dir, stopsInWrites)); err == nil {
		wrapped = append(wrapped, stopWriters()...)
	}
	for _, n := range wrapped {
		must(t, os.Rename(filepath.Join(c.bin, n), filepath.Join(behind, n)))
		must(t, os.Symlink(self, filepath.Join(c.bin, n)))
	}
	if first != "" {
		must(t, os.WriteFile(filepath.Join(c.dir, stopsFirst), []byte(first), 0o600))
	}
	env := c.env
	c.env = append(slices.Clip(c.env), carryStopsEnv+"="+c.dir)
	out, code := c.carry(t, more...)
	c.env = env
	if code != 0 || !strings.HasSuffix(out, "\ndevvm-carry done\n") { // packages may wait after it
		t.Fatalf("exit %d:\n%s", code, out)
	}
	for _, n := range wrapped {
		must(t, os.Remove(filepath.Join(c.bin, n)))
		must(t, os.Rename(filepath.Join(behind, n), filepath.Join(c.bin, n)))
	}
	_ = os.Remove(filepath.Join(c.dir, stopsFirst))
	stops, err = filepath.Glob(filepath.Join(snaps, "*.tar"))
	must(t, err)
	for i, s := range stops {
		stops[i] = strings.TrimSuffix(s, ".tar")
	}
	if len(stops) < least {
		t.Fatalf("it stopped only %d times", len(stops))
	}
	u.places = stopPlaces(t, snaps)
	stops, u.digests = distinctStops(t, stops)
	return stops, func(s string) {
		unpackStop(t, c, s)
		if b, err := os.ReadFile(s + ".marks"); err == nil { //nolint:gosec // G304: the harness's own file
			must(t, os.WriteFile(filepath.Join(c.dir, "marks"), b, 0o600))
		}
		redate(t, c)
	}
}

// stopPlaces is the place of each stop that a run made in the folder snaps,
// by its number, in the order that the run came to them: each has its
// command's file there.
func stopPlaces(t *testing.T, snaps string) map[string]int {
	t.Helper()
	commands, err := filepath.Glob(filepath.Join(snaps, "*.command"))
	must(t, err)
	nums := make([]int, 0, len(commands))
	for _, f := range commands {
		n, err := strconv.Atoi(strings.TrimSuffix(filepath.Base(f), ".command"))
		must(t, err)
		nums = append(nums, n)
	}
	slices.Sort(nums)
	place := make(map[string]int, len(nums))
	for i, n := range nums {
		place[strconv.Itoa(n)] = i
	}
	return place
}

// distinctStops is stops in the order that the run came to them, without
// those whose copy is the same as an earlier one's, which it deletes, and
// each one's digests. Two copies are the same when every entry of their
// archives is, with all that tar keeps of it (its times, owner, mode and
// attributes too), and so are their marks: unpacked, they're the same VM,
// so a run that goes on from either does the same, and a case checks the
// same. The one entry that doesn't count is what move/carry/tmp holds, the
// carry's lists, which every run deletes before it reads any (carry and
// plan in carry.sh).
func distinctStops(t *testing.T, stops []string) ([]string, map[string]stopDigest) {
	t.Helper()
	slices.SortFunc(stops, func(a, b string) int {
		x, _ := strconv.Atoi(filepath.Base(a))
		y, _ := strconv.Atoi(filepath.Base(b))
		return x - y
	})
	seen, out, digests := map[string]bool{}, stops[:0], map[string]stopDigest{}
	for _, s := range stops {
		if d := digestStop(t, s); !seen[d.copy] {
			seen[d.copy] = true
			out = append(out, s)
			digests[s] = d
			continue
		}
		must(t, os.Remove(s+".tar"))
	}
	return out, digests
}

// stopDigest is what a stop's copy is, read once: copy, a digest of each
// entry of its archive as tar has it, but for the carry's lists, and the
// marks (distinctStops); state, a digest of all that a run that goes on from
// it reads, which the matrix's stops are told apart by (mxMatrix.collect);
// and marks, the carry's own files there, which phases goes by.
type stopDigest struct {
	copy, state, marks string
}

// digestStop reads the stop snap's copy once, for its three digests.
func digestStop(t *testing.T, snap string) stopDigest {
	t.Helper()
	f, err := os.Open(snap + ".tar") //nolint:gosec // G304: the harness's own file
	must(t, err)
	defer func() { must(t, f.Close()) }()
	whole, state := sha256.New(), sha256.New()
	lists := carryMove + "/carry/tmp"
	var all, marks []string
	for r := tar.NewReader(f); ; {
		e, err := r.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		must(t, err)
		b, err := io.ReadAll(r)
		must(t, err)
		name := strings.TrimSuffix(strings.TrimPrefix(e.Name, "./"), "/")
		if name == lists || strings.HasPrefix(name, lists+"/") {
			continue
		}
		fmt.Fprintf(whole, "%#v\x00", *e)
		whole.Write(b)
		if name == carryMove+"/packages.log" {
			continue
		}
		if up, base := filepath.Dir(name), filepath.Base(name); up == carryMove || up == carryMove+"/carry" {
			marks = append(marks, strings.TrimPrefix(up+"/"+base, carryMove+"/"))
		}
		all = append(all, fmt.Sprintf("%s %c %o %s %s", name, e.Typeflag, e.Mode, e.Linkname, b))
	}
	b, err := os.ReadFile(snap + ".marks") //nolint:gosec // G304: the harness's own file
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	fmt.Fprintf(whole, "\x00marks %t %q", err == nil, b)
	slices.Sort(all)
	for _, e := range all {
		state.Write([]byte(e + "\x00"))
	}
	state.Write(b)
	return stopDigest{copy: fmt.Sprintf("%x", whole.Sum(nil)), state: fmt.Sprintf("%x", state.Sum(nil)), marks: strings.Join(marks, " ")}
}

// A stop's copy, made by the test binary, unpacks with GNU tar to the same
// tree as GNU tar's own copy of it, with every kind of path that the stop
// cases plant, and a tree copied twice, read and given its modes again in
// between, gives one copy.
func TestStopSnapshotLikeTar(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		skiptest.Skip(t, skiptest.NotOS("linux"), "the stop cases run on Linux alone, where tar is GNU's")
	}
	c := &carrier{slimHarness: newSlimHarness(t)}
	long := "opt/" + strings.Repeat("l", 120) + "/" + strings.Repeat("n", 120)
	c.plant(t, "", forest{
		"etc/a": aFile("a").mode(0o600), "etc/b": aName("etc/a"), "etc/x/y": aFile("y").mode(0o4755), "etc/l": aLink("a"), "etc/nowhere": aLink("/nowhere"),
		"var/p": {kind: 'p', perm: 0o640}, "var/s": {kind: 's'}, "var/gone": aGap(), "var/null": {kind: 'c', body: "1:3"},
		"usr/d": aDir().mode(0o700), "usr/d/e": aFile(""), long: aFile("long"), "home/me/.f": aFile("f").own("1000:1000"),
		"root/attr": aFile("attr").attr("user.x", "1"), "root/opaque": anOpaque(),
	})
	when := time.Date(2026, 1, 2, 3, 4, 5, 678_000_000, time.UTC)
	for _, p := range []string{"etc/x/y", "etc/x", "usr/d"} {
		must(t, os.Chtimes(filepath.Join(c.root, p), when, when))
	}
	snaps := t.TempDir()
	ours, gnus := filepath.Join(snaps, "ours"), filepath.Join(snaps, "gnu")
	must(t, writeSnapshot(c.root, ours+".tar"))
	tar, err := exec.LookPath("tar")
	must(t, err)
	// As a stop's copy was made: GNU tar warns of the socket, which it leaves out, and goes on.
	out, _ := exec.CommandContext(t.Context(), tar, append([]string{"-cf", gnus + ".tar", "-C", c.root}, strings.Fields(carryTops)...)...).CombinedOutput() //nolint:gosec // G204: the harness's own paths
	if _, err := os.Stat(gnus + ".tar"); err != nil {
		t.Fatalf("GNU tar made no copy: %v\n%s", err, out)
	}
	for _, s := range []string{ours, gnus} {
		must(t, copyMarks(c.dir, s))
	}
	tree := func(s string) string {
		t.Helper()
		unpackStop(t, c, s)
		var b strings.Builder
		b.WriteString(c.shape(t))
		must(t, filepath.WalkDir(c.root, func(p string, e fs.DirEntry, err error) error {
			if err != nil || e.Type()&fs.ModeSymlink != 0 {
				return err
			}
			fi, err := e.Info()
			if rel, _ := filepath.Rel(c.root, p); err == nil && rel != "." {
				fmt.Fprintf(&b, "%s at %d\n", rel, fi.ModTime().Unix())
			}
			return err
		}))
		a, err := os.Stat(filepath.Join(c.root, "etc/a"))
		must(t, err)
		other, err := os.Stat(filepath.Join(c.root, "etc/b"))
		must(t, err)
		fmt.Fprintf(&b, "etc/b is etc/a: %t\n", os.SameFile(a, other))
		return b.String()
	}
	if got, want := tree(ours), tree(gnus); got != want {
		t.Errorf("the test binary's copy unpacks to\n%s\nand GNU tar's to\n%s", missing(got, want), missing(want, got))
	}
	if strings.Contains(tree(ours), "var/s ") {
		t.Error("the copy has the socket")
	}
	// One tree copied twice, read and given its modes again in between, which changes when its files were read and
	// last changed.
	again := filepath.Join(snaps, "again")
	must(t, writeSnapshot(c.root, again+".tar"))
	must(t, copyMarks(c.dir, again))
	must(t, filepath.WalkDir(c.root, func(p string, e fs.DirEntry, err error) error {
		if err != nil || e.Type()&fs.ModeSymlink != 0 {
			return err
		}
		fi, err := e.Info()
		if err != nil {
			return err
		}
		if e.Type().IsRegular() {
			if _, err := os.ReadFile(p); err != nil { //nolint:gosec // G304: the harness's own root
				return err
			}
		}
		return os.Chmod(p, fi.Mode()) //nolint:gosec // G122: the test's own tree, which nothing else changes
	}))
	twice := filepath.Join(snaps, "twice")
	must(t, writeSnapshot(c.root, twice+".tar"))
	must(t, copyMarks(c.dir, twice))
	if a, b := digestStop(t, again), digestStop(t, twice); a.copy != b.copy {
		t.Error("one tree, copied twice, gives two copies")
	}
}
