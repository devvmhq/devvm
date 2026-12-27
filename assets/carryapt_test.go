package assets

import (
	"archive/tar"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/devvmhq/devvm/internal/exectest"
)

// madeAt is when the packages' files were made: 2020-01-01.
const madeAt = 1577836800

// deb is a package that a carry's archive has.
type deb struct {
	Name, Version     string
	Arch              string // amd64 when it's empty
	Files, Conf       map[string]string
	Needs, Conflicts  []string
	Links             map[string]string // its links, and where each leads
	Folders           []string
	Fails             string // configure, unpack or purge, for one whose script or files fail, hang, full for a disk that fills up, or state for one that its old state fails
	Deletes           string // what its script deletes, once it's here
	Writes            string // what its script writes its name to
	Replaces          bool   // that it puts a new file there, not through what's there
	Unfetched, Hidden bool   // a download that fails, and one that no list has
	Local             bool   // one that a source has in the VM's /srv
	Unsummed          bool   // one that ships no sums of its files

	// More of what its script does, by path: write (through a link), replace or delete, and read, which its
	// script before the unpack does, and fails on a link that leads nowhere.
	Script map[string]string
}

func (d deb) id() string {
	if d.Arch != "" && d.Arch != "amd64" && d.Arch != "all" {
		return d.Name + ":" + d.Arch
	}
	return d.Name
}

// modeOf is the mode that a package gives a file: one can run a program.
func modeOf(p string) fs.FileMode {
	if d := filepath.Dir(p); d == "usr/bin" || d == "usr/games" {
		return 0o755
	}
	return 0o644
}

// The files beside the root that a carry's apt goes by.
const (
	archiveFile  = "archive.json"
	updateFile   = "update.says" // what apt-get update says when it fails
	midwayFile   = "midway"      // a script that runs between an unpack and its configure
	failsFile    = "apt.fails"   // what an install says that fails for no package's sake
	lockedFile   = "apt.locked"  // another apt has the lock, until the first command that finds it so
	unpurgedFile = "unpurged"    // no purge works
	aptRan       = "apt.ran"     // each command that could have changed something
)

// archive gives the machine's apt its packages.
func (c *carrier) archive(t *testing.T, debs ...deb) {
	t.Helper()
	b, _ := json.Marshal(debs) // strings, booleans and maps of strings, which always marshal
	must(t, os.WriteFile(filepath.Join(c.dir, archiveFile), b, 0o600))
}

// packaged has the script find apt, dpkg and timeout, which are fakes over
// the harness's root also where all else is real, since a root of its own
// is all that they may change.
func (c *carrier) packaged(t *testing.T) {
	t.Helper()
	c.fakes(t, "apt-get", "apt-cache", "apt-mark", "dpkg", "dpkg-deb", "dpkg-query")
	c.fake(t, "timeout", `[ "$1 $2" = "-k 60" ] || exit 1
shift 3; "$@"; rc=$?
[ ! -f "$T/hung" ] || { /bin/rm -f "$T/hung"; exit 124; }
exit $rc`)
	c.fake(t, "sleep", "")
	c.fake(t, "dirname", `exec /usr/bin/dirname "$@"`)
}

// dpkgEntry is one of a status file.
type dpkgEntry struct {
	name, arch, version, want, state, configured string
	conf                                         map[string]string
	rest                                         string
}

func (e *dpkgEntry) id() string { return deb{Name: e.name, Arch: e.arch}.id() }

// aptMachine is the harness's root, as apt and dpkg see it.
type aptMachine struct {
	dir, root string
	m         fakeMarks
	order     []string
	have      map[string]*dpkgEntry
	debs      []deb
	bad       bool
	exclude   []*regexp.Regexp // what the carry has dpkg leave out
}

func readStatus(f string) (order []string, have map[string]*dpkgEntry, bad bool) {
	b, _ := os.ReadFile(f) //nolint:gosec // G304: the harness's own file, and none is an empty one
	have = map[string]*dpkgEntry{}
	for p := range strings.SplitSeq(string(b), "\n\n") {
		if strings.TrimSpace(p) == "" {
			continue
		}
		e := &dpkgEntry{conf: map[string]string{}}
		conf := false
		for l := range strings.SplitSeq(strings.Trim(p, "\n"), "\n") {
			key, v, _ := strings.Cut(l, ": ")
			f := strings.Fields(l)
			switch {
			case conf && strings.HasPrefix(l, " ") && len(f) > 1:
				e.conf[f[0]] = f[1]
				continue
			case strings.HasPrefix(l, "Conffiles:"):
				conf = true
				continue
			case key == "Package":
				e.name = v
			case key == "Architecture":
				e.arch = v
			case key == "Version":
				e.version = v
			case key == "Config-Version":
				e.configured = v
			case key == "Status" && len(f) == 4:
				e.want, e.state = f[1], f[3]
			case strings.HasPrefix(l, " "), strings.Contains(l, ": "):
				e.rest += l + "\n"
			default:
				bad = true
			}
			conf = false
		}
		if e.name == "" || e.state == "" || have[e.id()] != nil {
			bad = true
			continue
		}
		order = append(order, e.id())
		have[e.id()] = e
	}
	return order, have, bad
}

func newAptMachine(m fakeMarks, dir string) *aptMachine {
	a := &aptMachine{dir: dir, root: filepath.Join(dir, "root"), m: m}
	a.order, a.have, a.bad = readStatus(a.at("var/lib/dpkg/status"))
	b, _ := os.ReadFile(filepath.Join(dir, archiveFile)) //nolint:gosec // G304: the harness's own file, and none is an empty archive
	_ = json.Unmarshal(b, &a.debs)                       // archive wrote it
	return a
}

func (a *aptMachine) at(p string) string { return filepath.Join(a.root, p) }

func (a *aptMachine) installed(id string) bool {
	return a.have[id] != nil && a.have[id].state == "installed"
}

func (a *aptMachine) save() error {
	var out strings.Builder
	for _, id := range a.order {
		e := a.have[id]
		if e == nil {
			continue
		}
		fmt.Fprintf(&out, "Package: %s\nStatus: %s ok %s\nArchitecture: %s\nVersion: %s\n", e.name, e.want, e.state, e.arch, e.version)
		if e.configured != "" && e.state != "installed" {
			fmt.Fprintf(&out, "Config-Version: %s\n", e.configured)
		}
		out.WriteString(e.rest)
		if len(e.conf) > 0 {
			out.WriteString("Conffiles:\n")
			for _, p := range slices.Sorted(maps.Keys(e.conf)) {
				fmt.Fprintf(&out, " %s %s\n", p, e.conf[p])
			}
		}
		out.WriteString("\n")
	}
	f := a.at("var/lib/dpkg/status")
	if err := os.WriteFile(f+"-new", []byte(out.String()), 0o644); err != nil { //nolint:gosec // G306: as dpkg's
		return err
	}
	return os.Rename(f+"-new", f)
}

func (a *aptMachine) deb(id, version string) *deb {
	for i := range a.debs {
		if d := &a.debs[i]; d.id() == id && !d.Hidden && (version == "" || d.Version == version) {
			return d
		}
	}
	return nil
}

// candidate is the newest version of a package that the archive has.
func (a *aptMachine) candidate(id string) string {
	best := ""
	for _, d := range a.debs {
		if d.id() == id && !d.Hidden && (best == "" || versions(d.Version, best) > 0) {
			best = d.Version
		}
	}
	return best
}

// versions compares two versions as far as the tests' go: numbers with dots.
func versions(x, y string) int {
	a, b := strings.Split(x, "."), strings.Split(y, ".")
	for i := range max(len(a), len(b)) {
		var m, n int
		if i < len(a) {
			m, _ = strconv.Atoi(a[i]) // what isn't a number is 0
		}
		if i < len(b) {
			n, _ = strconv.Atoi(b[i]) // what isn't a number is 0
		}
		if c := cmp.Compare(m, n); c != 0 {
			return c
		}
	}
	return 0
}

// solve is what an install of terms would do.
func (a *aptMachine) solve(terms []string) (add []*deb, remove []string, err error) {
	var need func(id, version string) error
	drop := func(id string) {
		if a.installed(id) && !slices.Contains(remove, id) {
			remove = append(remove, id)
		}
	}
	need = func(id, version string) error {
		if version == "" && (a.installed(id) || slices.ContainsFunc(add, func(d *deb) bool { return d.id() == id })) {
			return nil
		}
		d := a.deb(id, cmp.Or(version, a.candidate(id)))
		if d == nil {
			return fmt.Errorf("E: Unable to locate package %s", id)
		}
		if slices.Contains(add, d) {
			return nil
		}
		for _, n := range d.Needs {
			if err := need(n, ""); err != nil {
				return errors.New("E: Unable to satisfy dependencies. Reached two conflicting assignments:\n   1. " + id + " Depends " + n)
			}
		}
		for _, x := range d.Conflicts {
			drop(x)
		}
		add = append(add, d)
		return nil
	}
	for _, t := range terms {
		if id, ok := strings.CutSuffix(t, "-"); ok {
			drop(id)
			continue
		}
		id, version, _ := strings.Cut(t, "=")
		if err := need(id, version); err != nil {
			return nil, nil, err
		}
	}
	return slices.DeleteFunc(add, func(d *deb) bool { return a.installed(d.id()) && a.have[d.id()].version == d.Version }), remove, nil
}

func (a *aptMachine) keyOf(id string) string {
	for _, k := range []string{id, id + ":amd64"} {
		if _, err := os.Lstat(a.at("var/lib/dpkg/info/" + k + ".list")); err == nil {
			return k
		}
	}
	return id
}

// unpack puts a package's files in place, as dpkg does: a file of settings
// that the VM changed or deleted since the version that it's from stays so.
func (a *aptMachine) unpack(d *deb) error {
	old := a.have[d.id()]
	if old == nil {
		old = &dpkgEntry{conf: map[string]string{}}
		a.order = append(a.order, d.id())
	}
	list := []string{"/."}
	info := "var/lib/dpkg/info/" + a.keyOf(d.id())
	before, _ := os.ReadFile(a.at(info + ".list")) // none is an empty one
	put := map[string]bool{}
	add := func(p, body string) error {
		if a.excluded("/" + p) {
			return nil
		}
		put["/"+p] = true
		if err := os.MkdirAll(filepath.Dir(a.at(p)), 0o755); err != nil { //nolint:gosec // G301: as dpkg's
			return err
		}
		if err := a.m.remove(a.at(p)); err != nil {
			return err
		}
		return errors.Join(os.WriteFile(a.at(p), []byte(body), 0o600), os.Chmod(a.at(p), modeOf(p)))
	}
	e := &dpkgEntry{name: d.Name, arch: cmp.Or(d.Arch, "amd64"), version: d.Version, want: "install", state: "unpacked", configured: cmp.Or(old.configured, old.version), conf: map[string]string{}, rest: old.rest}
	for p, body := range d.Files {
		list = append(list, "/"+p)
		if err := add(p, body); err != nil {
			return err
		}
	}
	for p, to := range d.Links {
		list = append(list, "/"+p)
		if a.excluded("/" + p) {
			continue
		}
		put["/"+p] = true
		if err := errors.Join(os.MkdirAll(filepath.Dir(a.at(p)), 0o755), a.m.remove(a.at(p)), os.Symlink(to, a.at(p))); err != nil { //nolint:gosec // G301: as dpkg's
			return err
		}
		// dpkg dates a link as its package has it, which is older than any run.
		if err := unix.Lutimes(a.at(p), []unix.Timeval{{Sec: madeAt}, {Sec: madeAt}}); err != nil {
			return err
		}
	}
	for _, p := range d.Folders { // also when a link leads to one
		list = append(list, "/"+p)
		if a.excluded("/" + p) {
			continue
		}
		if err := os.MkdirAll(a.at(p), 0o755); err != nil { //nolint:gosec // G301: as dpkg's
			return err
		}
	}
	for p, body := range d.Conf {
		list = append(list, "/"+p)
		was := old.conf["/"+p]
		e.conf["/"+p] = md5Of(body)
		if a.excluded("/" + p) {
			// dpkg 1.23.7 keeps the sum of one that it leaves out while its list has it, and has none without.
			e.conf["/"+p] = "newconffile"
			if was != "" && slices.Contains(strings.Split(string(before), "\n"), "/"+p) {
				e.conf["/"+p] = was
			}
			continue
		}
		b, err := os.ReadFile(a.at(p))
		if err != nil && was != "" || err == nil && md5Of(string(b)) != was {
			continue
		}
		if err := add(p, body); err != nil {
			return err
		}
	}
	// dpkg deletes what the version before had and this one hasn't put there.
	for _, p := range slices.Backward(strings.Split(string(before), "\n")) {
		if fi, err := os.Stat(a.at(p)); p == "" || err != nil || fi.IsDir() || put[p] || old.conf[p] != "" || e.conf[p] != "" {
			continue
		}
		if err := a.m.remove(a.at(p)); err != nil {
			return err
		}
	}
	slices.Sort(list)
	a.have[d.id()] = e
	var sums strings.Builder
	for _, p := range slices.Sorted(maps.Keys(d.Files)) {
		if d.Unsummed && !put["/"+p] { // dpkg makes them itself, of what it has put in place
			continue
		}
		fmt.Fprintf(&sums, "%s  %s\n", md5Of(d.Files[p]), p)
	}
	if err := errors.Join(add(info+".md5sums", sums.String()), add(info+".list", strings.Join(list, "\n")+"\n")); err != nil {
		return err
	}
	return a.save()
}

// excluded says whether the carry's settings have dpkg leave a path out.
func (a *aptMachine) excluded(p string) bool {
	return slices.ContainsFunc(a.exclude, func(re *regexp.Regexp) bool { return re.MatchString(p) })
}

// excludes reads the --path-exclude options of apt's settings, whose * and
// ? stand for a / too.
func (a *aptMachine) excludes(settings string) error {
	b, err := os.ReadFile(settings) //nolint:gosec // G304: the harness's own file
	for _, m := range regexp.MustCompile(`"--path-exclude=([^"]*)"`).FindAllStringSubmatch(string(b), -1) {
		glob := strings.NewReplacer(`\*`, ".*", `\?`, ".").Replace(regexp.QuoteMeta(m[1]))
		a.exclude = append(a.exclude, regexp.MustCompile("^"+glob+"$"))
	}
	return err
}

// configure ends what's unpacked.
func (a *aptMachine) configure() error {
	var failed []string
	half := slices.DeleteFunc(slices.Clone(a.order), func(id string) bool {
		return a.have[id] == nil || a.have[id].state == "installed" || a.have[id].state == "config-files"
	})
	for range half { // each time, those whose needs are met by then
		for _, id := range half {
			e, d := a.have[id], a.deb(id, a.have[id].version)
			switch {
			case d == nil || e.state == "installed" || slices.Contains(failed, id) || slices.ContainsFunc(d.Needs, func(n string) bool { return !a.installed(n) }):
				continue
			case d.Fails == "configure":
				e.state = "half-configured"
				failed = append(failed, id)
				fmt.Fprintf(fakeErr(), "dpkg: error processing package %s (--configure):\n old %s package postinst maintainer script subprocess failed with exit status 7\n", id, id)
				continue
			case d.Fails == "hang":
				e.state = "half-configured"
				return errors.Join(a.save(), os.WriteFile(filepath.Join(a.dir, "hung"), nil, 0o600), errors.New(""))
			case len(d.Script) > 0:
				if err := a.script(d); err != nil {
					return err
				}
			case d.Deletes != "":
				if err := a.m.remove(a.at(d.Deletes)); err != nil {
					return err
				}
			case d.Writes != "":
				if d.Replaces { // as mv or ln -sf does, not through a link
					if err := a.m.remove(a.at(d.Writes)); err != nil {
						return err
					}
				}
				if err := os.WriteFile(a.at(d.Writes), []byte(d.Name), 0o644); err != nil { //nolint:gosec // G306: as a script's
					return err
				}
			}
			e.state, e.configured = "installed", ""
		}
	}
	for _, id := range half {
		if a.have[id].state != "installed" && !slices.Contains(failed, id) {
			failed = append(failed, id)
			fmt.Fprintf(fakeErr(), "dpkg: error processing package %s (--configure):\n dependency problems - leaving unconfigured\n", id)
		}
	}
	if err := a.save(); err != nil {
		return err
	}
	if len(failed) > 0 {
		return errors.New("Errors were encountered while processing:\n " + strings.Join(failed, "\n "))
	}
	return nil
}

// script does what d's script does to its paths, in their order: write puts
// "script NAME" in the file, through a link as a shell's > does, with the
// root for /, replace puts a new file in place of what's there, and delete
// takes it away.
func (a *aptMachine) script(d *deb) error {
	for _, p := range slices.Sorted(maps.Keys(d.Script)) {
		to := a.at(p)
		_, err := os.Lstat(to)
		switch d.Script[p] {
		case "delete":
			if err == nil {
				err = a.m.remove(to)
			} else {
				err = nil
			}
		case "replace":
			var gone error
			if err == nil {
				gone = a.m.remove(to)
			}
			err = errors.Join(gone, os.WriteFile(to, []byte("script "+d.Name+"\n"), 0o644)) //nolint:gosec // G306: as a script's
		case "read": // before the unpack, as readsNowhere has it
			err = nil
		case "write":
			if to, err = a.through(p); err == nil {
				err = errors.Join(os.MkdirAll(filepath.Dir(to), 0o755), os.WriteFile(to, []byte("script "+d.Name+"\n"), 0o644)) //nolint:gosec // G301, G306: as a script's
			}
		default:
			err = fmt.Errorf("no script %q", d.Script[p])
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// readsNowhere is the path that d's script reads before its unpack, and that
// is a link that leads nowhere, or "".
func (a *aptMachine) readsNowhere(d *deb) string {
	for _, p := range slices.Sorted(maps.Keys(d.Script)) {
		if d.Script[p] != "read" {
			continue
		}
		if fi, err := os.Lstat(a.at(p)); err != nil || fi.Mode()&fs.ModeSymlink == 0 {
			continue
		}
		if to, err := a.through(p); err != nil {
			return p
		} else if _, err := os.Lstat(to); err != nil {
			return p
		}
	}
	return ""
}

// through is the file below the root that writing to p writes to, once each
// link on the way is followed with the root for /.
func (a *aptMachine) through(p string) (string, error) {
	rest, at := strings.Split(strings.Trim(p, "/"), "/"), ""
	for n := 0; len(rest) > 0; {
		part := rest[0]
		rest = rest[1:]
		switch part {
		case "", ".":
			continue
		case "..":
			at = filepath.Dir(at)
			continue
		}
		next := filepath.Join(at, part)
		to, err := os.Readlink(a.at(next))
		if err != nil {
			at = next
			continue
		}
		if n++; n > 40 {
			return "", fmt.Errorf("%s: too many links", p)
		}
		if strings.HasPrefix(to, "/") {
			at = ""
		}
		rest = append(strings.Split(to, "/"), rest...)
	}
	return a.at(at), nil
}

func (a *aptMachine) removePackage(id string, purge bool) error {
	e := a.have[id]
	if e == nil {
		return nil
	}
	key := a.keyOf(id)
	b, _ := os.ReadFile(a.at("var/lib/dpkg/info/" + key + ".list")) // none is an empty one
	var conf []string
	for _, p := range slices.Backward(strings.Split(string(b), "\n")) { // what's in a folder goes before it
		if p == "" || p == "/." || e.conf[p] != "" && !purge {
			if p != "" && p != "/." {
				conf = append(conf, p)
			}
			continue
		}
		if fi, err := os.Lstat(a.at(p)); err == nil && !fi.IsDir() {
			if err := a.m.remove(a.at(p)); err != nil {
				return err
			}
		}
	}
	info := a.at("var/lib/dpkg/info/" + key)
	if err := a.m.remove(info + ".md5sums"); err != nil {
		return err
	}
	if len(conf) == 0 {
		a.have[id] = nil
		if err := a.m.remove(info + ".list"); err != nil {
			return err
		}
		return a.save()
	}
	e.want, e.state = "deinstall", "config-files"
	if err := os.WriteFile(info+".list", []byte(strings.Join(conf, "\n")+"\n"), 0o644); err != nil { //nolint:gosec // G306: as dpkg's
		return err
	}
	return a.save()
}

// midway is a stop between two of dpkg's changes, while a test collects its
// stops (carryStopsEnv), as its command "midway ", and runs the test's own
// script there (midwayFile), when it has one.
func (a *aptMachine) midway() error {
	a.m.write(a.dir)
	if dir := os.Getenv(carryStopsEnv); dir != "" {
		if err := carryStopSnapshot(dir, filepath.Join(dir, "root"), "midway "); err != nil {
			return err
		}
	}
	if _, err := os.Stat(filepath.Join(a.dir, midwayFile)); err != nil {
		return nil //nolint:nilerr // no script of the test's
	}
	return run(nil, "/bin/sh", filepath.Join(a.dir, midwayFile))
}

func (a *aptMachine) install(args []string) error {
	flags := map[string]bool{}
	var terms []string
	for _, x := range args {
		if strings.HasPrefix(x, "-") {
			flags[x] = true
		} else {
			terms = append(terms, x)
		}
	}
	add, remove, err := a.solve(terms)
	if err != nil {
		return err
	}
	for _, d := range add {
		if a.installed(d.id()) && versions(a.have[d.id()].version, d.Version) > 0 && !flags["--allow-downgrades"] {
			return aptSays("E: Packages were downgraded and -y was used without --allow-downgrades.")
		}
	}
	switch {
	case flags["-s"]:
		for _, id := range remove {
			fmt.Fprintf(fakeOut(), "Remv %s [%s]\n", id, a.have[id].version)
		}
		for _, d := range add {
			was := ""
			if a.installed(d.id()) {
				was = "[" + a.have[d.id()].version + "] "
			}
			fmt.Fprintf(fakeOut(), "Inst %s %s(%s Test:1/stable [amd64])\n", d.id(), was, d.Version)
		}
		return nil
	case flags["--print-uris"]:
		for _, d := range add {
			if d.Unfetched {
				fmt.Fprintf(fakeOut(), "'http://archive/%s.deb' %s.deb 1 SHA256:0\n", d.Name, d.Name)
			}
			if d.Local {
				fmt.Fprintf(fakeOut(), "'file:/srv/%s_%s.deb' %s.deb 1 SHA256:0\n", d.Name, d.Version, d.Name)
			}
		}
		return nil
	case slices.ContainsFunc(add, func(d *deb) bool { return d.Unfetched }):
		return errors.New("E: Failed to fetch http://archive/x.deb  Connection timed out")
	case flags["--download-only"]:
		for _, d := range add {
			if err := os.WriteFile(a.at("var/cache/apt/devvm-carry/"+d.Name+"_"+d.Version+".deb"), nil, 0o600); err != nil && !d.Local {
				return err
			}
		}
		return nil
	case len(remove) > 0 && flags["--no-remove"]:
		return aptSays("E: Packages need to be removed but remove is disabled.")
	}
	if b, err := os.ReadFile(filepath.Join(a.dir, failsFile)); err == nil {
		return errors.New(string(b))
	}
	for _, id := range remove {
		if err := a.removePackage(id, false); err != nil {
			return err
		}
	}
	bad := false
	for _, d := range add {
		if d.Fails == "full" {
			fmt.Fprintf(fakeErr(), "dpkg: error processing archive /var/cache/apt/%s.deb (--unpack):\n cannot copy extracted data for './x' to '/x.dpkg-new': failed to write (No space left on device)\n", d.Name)
			return errors.New("E: Sub-process /usr/bin/dpkg returned an error code (1)")
		}
		if _, err := os.Lstat(a.at("var/lib/" + d.Name + "/old")); err == nil && d.Fails == "state" {
			fmt.Fprintf(fakeErr(), "dpkg: error processing archive /var/cache/apt/%s_%s_amd64.deb (--unpack):\n new %s package pre-installation script subprocess failed with exit status 127\n", d.Name, d.Version, d.Name)
			bad = true
			continue
		}
		if p := a.readsNowhere(d); p != "" {
			fmt.Fprintf(fakeErr(), "dpkg: error processing archive /var/cache/apt/%s_%s_amd64.deb (--unpack):\n new %s package pre-installation script subprocess failed with exit status 1: /%s leads nowhere\n", d.Name, d.Version, d.Name, p)
			bad = true
			continue
		}
		if d.Fails == "unpack" {
			fmt.Fprintf(fakeErr(), "dpkg: error processing archive /var/cache/apt/%s_%s_%s.deb (--unpack):\n trying to overwrite '/usr/bin/git', which is also in package git 2\n", d.Name, d.Version, cmp.Or(d.Arch, "amd64"))
			bad = true
			continue
		}
		if err := a.unpack(d); err != nil {
			return err
		}
	}
	if err := a.midway(); err != nil {
		return err
	}
	if bad { // apt stops at the first archive that fails
		return errors.New("E: Sub-process /usr/bin/dpkg returned an error code (1)")
	}
	if err := a.configure(); err != nil {
		return errors.New(err.Error() + "\nE: Sub-process /usr/bin/dpkg returned an error code (1)")
	}
	return nil
}

// aptGet, whose first arguments are the carry's own settings.
func (a *aptMachine) aptGet(args []string) error {
	if len(args) < 3 || args[0] != "-c" {
		return errors.New("E: apt-get without the carry's settings")
	}
	if err := a.excludes(args[1]); err != nil {
		return err
	}
	if os.Remove(filepath.Join(a.dir, lockedFile)) == nil {
		return errors.New("E: Could not get lock /var/lib/apt/lists/lock. It is held by process 1726 (apt-get)")
	}
	args = args[2:]
	parts := a.at("etc/apt/sources.list.d")
	for args[0] == "-o" {
		parts = strings.TrimPrefix(args[1], "Dir::Etc::sourceparts=")
		args = args[2:]
	}
	files, err := filepath.Glob(parts + "/*")
	if err != nil {
		return err
	}
	for _, f := range files {
		if b, _ := os.ReadFile(f); strings.Contains(string(b), "conflicting") { //nolint:gosec // G304: the harness's own, and none is a sound one
			return aptSays("E: Conflicting values set for option Signed-By regarding source http://archive/")
		}
	}
	if a.bad {
		return aptSays("E: The package lists or status file could not be parsed or opened.")
	}
	switch {
	case args[0] == "indextargets":
		return nil
	case args[0] == "update":
		if b, err := os.ReadFile(filepath.Join(a.dir, updateFile)); err == nil {
			fmt.Fprint(fakeOut(), string(b))
			return errors.New("") // it has said why
		}
		return nil
	case slices.Contains(args, "install"):
		return a.install(slices.DeleteFunc(args, func(s string) bool { return s == "install" }))
	}
	return fmt.Errorf("E: no fake for apt-get %q", args)
}

func (a *aptMachine) aptCache(args []string) error {
	args = args[2:]
	for _, id := range args[1:] {
		if a.candidate(id) == "" && !a.installed(id) {
			continue
		}
		switch args[0] {
		case "madison":
			for _, d := range a.debs {
				if d.id() == id && !d.Hidden {
					fmt.Fprintf(fakeOut(), "%10s | %s | http://archive stable/main amd64 Packages\n", id, d.Version)
				}
			}
		case "policy":
			best := a.candidate(id)
			if a.installed(id) && (best == "" || versions(a.have[id].version, best) > 0) {
				best = a.have[id].version
			}
			fmt.Fprintf(fakeOut(), "%s:\n  Installed: x\n  Candidate: %s\n  Version table:\n", id, best)
		}
	}
	return nil
}

func (a *aptMachine) aptMark(args []string) error {
	args = args[2:]
	marks := a.at("var/lib/apt/extended_states")
	b, _ := os.ReadFile(marks) //nolint:gosec // G304: the harness's own, and none is an empty one
	for _, id := range args[1:] {
		if !a.installed(id) {
			return fmt.Errorf("E: %s isn't installed", id)
		}
		d := a.have[id]
		entry := fmt.Sprintf("Package: %s\nArchitecture: %s\nAuto-Installed: 1\n\n", d.name, d.arch)
		switch args[0] {
		case "hold":
			d.want = "hold"
		case "auto":
			b = append(b, entry...)
		case "manual":
			b = []byte(strings.ReplaceAll(string(b), entry, ""))
		}
	}
	if args[0] == "hold" {
		return a.save()
	}
	if err := os.MkdirAll(filepath.Dir(marks), 0o755); err != nil { //nolint:gosec // G301: as apt's
		return err
	}
	return os.WriteFile(marks, b, 0o644) //nolint:gosec // G306: as apt's
}

func (a *aptMachine) dpkg(args []string) error {
	args = slices.DeleteFunc(slices.Clone(args), func(s string) bool { return strings.HasPrefix(s, "--no-force-") || strings.HasPrefix(s, "--force-") })
	switch args[0] {
	case "--print-architecture":
		fmt.Fprintln(fakeOut(), "amd64")
	case "--compare-versions":
		if c := versions(args[1], args[3]); args[2] != "gt" || c <= 0 {
			return errors.New("")
		}
	case "--set-selections": // none, which only has it take in its notes
	case "--configure":
		return a.configure()
	case "--add-architecture":
		return os.WriteFile(a.at("var/lib/dpkg/arch"), []byte("amd64\n"+args[1]+"\n"), 0o644) //nolint:gosec // G306: as dpkg's
	case "--remove", "--purge":
		for _, id := range args[1:] {
			if _, err := os.Stat(filepath.Join(a.dir, unpurgedFile)); err == nil && args[0] == "--purge" {
				return fmt.Errorf("dpkg: error processing package %s (--purge):\n old postrm script failed", id)
			}
			if err := a.removePackage(id, args[0] == "--purge"); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("no fake for dpkg %q", args)
	}
	return nil
}

// contents is the archive in a package's file, for its names.
func (a *aptMachine) contents(args []string) error {
	name, version, _ := strings.Cut(strings.TrimSuffix(filepath.Base(args[1]), ".deb"), "_")
	i := slices.IndexFunc(a.debs, func(d deb) bool { return d.Name == name && d.Version == version })
	if args[0] != "--fsys-tarfile" || i < 0 {
		return fmt.Errorf("dpkg-deb: no fake for %q", args)
	}
	w := tar.NewWriter(fakeOut())
	for _, p := range a.debs[i].Folders {
		if err := w.WriteHeader(&tar.Header{Name: "./" + p + "/", Mode: 0o755, Typeflag: tar.TypeDir}); err != nil {
			return err
		}
	}
	for _, p := range slices.Concat(slices.Collect(maps.Keys(a.debs[i].Files)), slices.Collect(maps.Keys(a.debs[i].Conf))) {
		if err := w.WriteHeader(&tar.Header{Name: "./" + p, Mode: 0o644}); err != nil {
			return err
		}
	}
	return w.Close()
}

// aptSays is an error in apt's own words, which the script reads as apt
// writes them.
func aptSays(line string) error { return errors.New(line) }

// carryApt runs one of apt's or dpkg's commands over the harness's root.
func carryApt(m fakeMarks, dir, name string, args []string) error {
	a := newAptMachine(m, dir)
	if name != "apt-cache" && !slices.Contains(args, "--print-architecture") && !slices.Contains(args, "--compare-versions") && !slices.Contains(args, "-s") && !slices.Contains(args, "--print-uris") {
		f, err := os.OpenFile(filepath.Join(dir, aptRan), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600) //nolint:gosec // G304: the harness's own file
		if err != nil {
			return err
		}
		fmt.Fprintln(f, name, strings.Join(args, " "))
		if err := f.Close(); err != nil {
			return err
		}
	}
	switch name {
	case "apt-get":
		return a.aptGet(args)
	case "apt-cache":
		return a.aptCache(args)
	case "apt-mark":
		return a.aptMark(args)
	case "dpkg":
		return a.dpkg(args)
	case "dpkg-deb":
		return a.contents(args)
	}
	if _, _, bad := readStatus(strings.TrimPrefix(args[0], "--admindir=") + "/status"); bad {
		return errors.New("dpkg-query: error: parsing file 'status'")
	}
	return nil
}

// carryRan is each command of apt's or dpkg's that could have changed
// something.
func carryRan(t *testing.T, c *carrier) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(c.dir, aptRan))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(b)
}

// carryHas is the version of a package that's installed, and its state for
// any other one.
func carryHas(t *testing.T, c *carrier, id string) string {
	t.Helper()
	_, have, bad := readStatus(filepath.Join(c.root, "var/lib/dpkg/status"))
	switch e := have[id]; {
	case bad:
		t.Fatal("dpkg can't read its status")
	case e == nil:
		return ""
	case e.state != "installed":
		return e.state
	default:
		return e.version + map[bool]string{true: " held"}[e.want == "hold"]
	}
	return ""
}

// ofPackage is what a VM that installed d over old has of it.
func ofPackage(d deb) (files forest, entry string) {
	files = forest{}
	list, sums := []string{"/."}, ""
	entry = "Package: " + d.Name + "\nStatus: install ok installed\nArchitecture: " + cmp.Or(d.Arch, "amd64") + "\nVersion: " + d.Version + "\n"
	for _, p := range slices.Sorted(maps.Keys(d.Files)) {
		files[p] = aFile(d.Files[p]).mode(modeOf(p))
		list = append(list, "/"+p)
		sums += md5Of(d.Files[p]) + "  " + p + "\n"
	}
	for p, to := range d.Links {
		files[p] = aLink(to)
		list = append(list, "/"+p)
	}
	for _, p := range d.Folders {
		files[p] = aDir()
		list = append(list, "/"+p)
	}
	if len(d.Conf) > 0 {
		entry += "Conffiles:\n"
	}
	for _, p := range slices.Sorted(maps.Keys(d.Conf)) {
		files[p] = aFile(d.Conf[p])
		list = append(list, "/"+p)
		entry += " /" + p + " " + md5Of(d.Conf[p]) + "\n"
	}
	files["var/lib/dpkg/info/"+d.id()+".list"] = aFile(strings.Join(list, "\n") + "\n")
	files["var/lib/dpkg/info/"+d.id()+".md5sums"] = aFile(sums)
	return files, entry + "\n"
}

// installedVM is a VM that installed debs before it moved, and changed more.
func installedVM(more forest, debs ...deb) carryVM {
	status, all := carryStack("1")["var/lib/dpkg/status"].body, forest{}
	for _, d := range debs {
		files, entry := ofPackage(d)
		all = all.with(files)
		status += entry
	}
	all["var/lib/dpkg/status"] = aFile(status)
	return movedVM(all.with(more))
}

// A Nix store's paths.
const (
	nixPaths    = "nix/store/"
	nixRoot     = "nix/var/nix/profiles/per-user/root/profile"
	nixOwn      = nixPaths + "00000000000000000000000000000000-profile"
	nixHello    = "/" + nixPaths + "11111111111111111111111111111111-hello-2.12"
	nixHelloMan = "/" + nixPaths + "22222222222222222222222222222222-hello-2.12-man"
	nixRg       = "/" + nixPaths + "33333333333333333333333333333333-ripgrep-14.1"
	nixItself   = "/" + nixPaths + "44444444444444444444444444444444-nix-2.33"
)

// carryNixed gives the new system a Nix whose root has a profile of
// nix-env's, or of nix profile's when it's modern, with that Nix alone.
func carryNixed(t *testing.T, c *carrier, modern bool) {
	t.Helper()
	// The carry reads a profile's manifest with jq, which no other case's VM has, so no other has jq on its PATH.
	c.lend(t, "jq")
	for _, p := range []string{nixHello, nixHelloMan, nixRg, nixItself} {
		c.put(t, p[1:]+"/x", "x")
	}
	manifest, body := "manifest.nix", "nix-2.33  "+nixItself+"\n"
	if modern {
		manifest, body = "manifest.json", `{"elements":{"nix":{"storePaths":["`+nixItself+`"]}}}`
	}
	c.put(t, nixOwn+"/"+manifest, body)
	must(t, os.MkdirAll(filepath.Join(c.root, nixOwn, "bin"), 0o750))
	// Each change is a new profile, which the link leads to from then on.
	const start = `printf '%s\n' "${0##*/} $*" >> "$T/nix.ran"
[ ! -f "$T/nix.fails" ] || { echo "error: it's broken" >&2; exit 1; }
renew() {
  n=$(/bin/ls "$R/nix/store" | /usr/bin/wc -l | /usr/bin/tr -d ' ')
  new=/nix/store/0000000000000000000000000000000$n-profile
  /bin/cp -R "$R$(/usr/bin/readlink "$R$link-1-link")" "$R$new"
  /bin/rm -f "$R$link-1-link"
  /bin/ln -s "$new" "$R$link-1-link"
}
`
	for name, body := range map[string]string{
		"nix-env": `shift 2
if [ "$1" = -p ]; then link=$2; else [ "$1 $2 $3 $4" = "--option substitute false -p" ] || exit 1; link=$5; shift 3; fi
shift 2
case "$1 $2" in
"-q --out-path") /bin/cat "$R$(/usr/bin/readlink "$R$link-1-link")/manifest.nix" ;;
"-i --preserve-installed") shift 2; renew; for p; do n=${p#/nix/store/*-}; echo "$n  $p" >> "$R$new/manifest.nix"; done ;;
*) exit 1 ;;
esac`,
		"nix": `[ "$1 $2 $3 $4 $5 $6 $7 $8 $9" = "--store local --extra-experimental-features nix-command --option substitute false profile add" ] || exit 1
shift 9
[ "$1" = --profile ] || exit 1
link=$2; shift 2; renew
for p; do n=${p#/nix/store/*-}; "$T/bin/jq" -c --arg n "${n%%-[0-9]*}" --arg p "$p" '.elements[$n] |= {storePaths: ((.storePaths // []) + [$p])}' "$R$new/manifest.json" > "$T/m"; /bin/cp "$T/m" "$R$new/manifest.json"; done`,
	} {
		s := "#!/bin/sh\nT=" + shellQuote(c.dir) + " R=" + shellQuote(c.root) + "\n" + start + body + "\n"
		must(t, exectest.WriteFile(filepath.Join(c.root, nixOwn, "bin", name), []byte(s), 0o755))
	}
	for link, to := range map[string]string{
		nixRoot: "profile-1-link", nixRoot + "-1-link": "/" + nixOwn, "nix/var/nix/profiles/default": "/" + nixRoot,
	} {
		must(t, os.MkdirAll(filepath.Dir(filepath.Join(c.root, link)), 0o750))
		must(t, os.Symlink(to, filepath.Join(c.root, link)))
	}
}

// carryInNix is the new profile's manifest.
func carryInNix(t *testing.T, c *carrier) string {
	t.Helper()
	to, err := os.Readlink(filepath.Join(c.root, nixRoot+"-1-link"))
	must(t, err)
	return c.read(t, to+"/manifest.nix") + c.read(t, to+"/manifest.json")
}
