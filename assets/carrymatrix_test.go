package assets

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/exectest"
	"github.com/devvmhq/devvm/internal/skiptest"
)

// The matrix proves the carry's rule for the files below /etc: for every
// path, in every state that a stop can leave, each version that's the
// user's is in place, or aside below carried and named in the report, or in
// one of the carry's own copies, from which the next run puts it aside and
// names it before anything changes the path. contributing/tests.md says
// what it covers and why that's every case.
//
// One VM has a path for each kind of path and each thing that a package's
// script can do to it: write it (through a link), replace it, delete it or
// leave it, in the first run, the second or the third. Package a installs in
// the first run, b in the second and c in the third, each waiting until then.
// The matrix stops each run before each command that changes a file, and in
// dpkg between an unpack and its configure; at each stop the user does one
// thing to every path, the record of /etc stays or is gone, and the carry
// goes on to its end. Stops that leave the same state are one.

// carryMatrixEnv runs every action at every stop. Without it, each stop has
// one of them in turn, so every stop and every action runs, and the gate
// stays fast.
const carryMatrixEnv = "DEVVM_CARRY_MATRIX"

// The kinds of path, each below etc/mx with one of mxScripts after a dot.
var ( //nolint:gochecknoglobals // tables that nothing changes
	mxKinds = []string{
		"stack",     // the stacks have it, the old one and the new one each its own version, and the VM didn't change it
		"stacklink", // the stacks have a link there, which the VM didn't change
		"pristine",  // a file of settings of the stacks' package mxs, as it ships it
		"deleted",   // the stacks have it, and the user had deleted it
		"absent",    // nobody has it, until the user makes it
		"new",       // the user made it, and the stacks have none: the plan puts it in place
		"edit",      // the user changed the stacks' file, which the new stack has as the old one did
		"editd",     // the user changed it, and the new stack has another version, which goes beside as .dpkg-dist
		"beside",    // as editd, with the script's change to the .dpkg-dist beside it
		"linkfile",  // a link of the user's where the stacks have a file
		"link",      // a link of the user's that leads to a file, put in place at the first settle
		"link2",     // a link of the user's that leads nowhere, put in place at the second settle, after the scripts
		"conf",      // a file of settings of b's, the user's package, as b ships it: the plan puts it in place before b
		"confe",     // one of b's that the user changed
		"big",       // the user's file, too big to hash
		"bigstack",  // the stacks' file, too big to hash
		"mode",      // the stacks' file, whose mode alone the user changed
		"moded",     // so, where the new stack has other contents
	}
	// A script writes, replaces or deletes the path in run 1, 2 or 3.
	mxScripts = []string{"none", "w1", "r1", "d1", "w2", "r2", "d2", "w3", "r3", "d3"}
	// The files that both the user and the machine write, each with one script. Replacing a file is writing
	// it, and the second run is a later run as the third is.
	mxMixed = map[string]string{"etc/hosts": "w1", "etc/environment": "d1", "etc/fstab": "w2", "etc/nix/nix.conf": "none"}
	// What the user does to every path at a stop or between runs.
	mxActions = []string{"none", "file", "link", "delete", "stack", "plan"}
)

// mxPath is one path of the matrix: below the root, its user's version in
// the old system, as repr has it, what a script does to it, whether each
// version of it is too big to hash, and what a package of the user's ships
// there.
type mxPath struct {
	rel, v0, script string
	big             bool
	shipped         string
	also            []string // more versions that count as the user's, which needn't stay anywhere
}

// mxBig is what the matrix's carry hashes at most, in KiB, and mxPad makes a
// file's contents bigger than that.
const mxBig = "1"

// mxParts is how many parts the cases of each run of stops are in, each of
// them a unit of carryUnitsFile, which a shard runs whole: 16, as the first
// run's cases take about 500 s on 4 cores of a Linux host, so a part of 8 of
// them would cost more on GitHub than a shard may.
const mxParts = 16

func mxPad(s string) string { return s + strings.Repeat("x", 3000) + "\n" }

// mxVM is the matrix's VM, its paths and the packages a, b and c.
func mxVM() (carryVM, []mxPath, [3]deb) {
	vm := movedVM(nil)
	debs := [3]deb{}
	for i, n := range []string{"a", "b", "c"} {
		debs[i] = deb{Name: n, Version: "1", Files: map[string]string{"usr/bin/" + n: n}, Conf: map[string]string{}, Script: map[string]string{}}
	}
	var paths []mxPath
	oldStack, newStack, mine, after := forest{}, forest{}, forest{}, forest{}
	conf := map[string][2]string{}
	for _, k := range mxKinds {
		for _, s := range mxScripts {
			name := k + "." + s
			rel := "etc/mx/" + name
			p := mxPath{rel: rel, script: s, big: strings.HasPrefix(k, "big")}
			switch k {
			case "conf", "confe":
				debs[1].Conf[rel] = "c " + name + "\n"
				// As b shipped it, it's b's, not the user's.
				if k == "confe" {
					after[rel] = aFile("u0 " + name + "\n")
					p.v0 = "f:" + after[rel].body
				}
				p.shipped = "f:" + debs[1].Conf[rel]
			case "mode":
				oldStack[rel], newStack[rel] = aFile("s "+name+"\n"), aFile("s "+name+"\n")
				mine[rel] = aFile("s " + name + "\n").mode(0o600)
			case "moded":
				// Either stack's contents, with the user's mode, are theirs, and the new stack's are what goes in place.
				oldStack[rel], newStack[rel] = aFile("s1 "+name+"\n"), aFile("s2 "+name+"\n")
				mine[rel] = aFile("s1 " + name + "\n").mode(0o600)
				p.also = []string{"f:s1 " + name + "\n", "f:s2 " + name + "\n"}
			case "stacklink":
				oldStack["etc/mxt/"+name], newStack["etc/mxt/"+name] = aFile("t\n"), aFile("t\n")
				oldStack[rel], newStack[rel] = aLink("../mxt/"+name), aLink("../mxt/"+name)
			case "big":
				mine[rel] = aFile(mxPad("u0 " + name))
			case "bigstack":
				oldStack[rel], newStack[rel] = aFile(mxPad("s1 "+name)), aFile(mxPad("s2 "+name))
			case "stack", "deleted":
				oldStack[rel], newStack[rel] = aFile("s1 "+name+"\n"), aFile("s2 "+name+"\n")
				if k == "deleted" {
					mine[rel] = aGap()
				}
			case "pristine":
				conf[rel] = [2]string{"p1 " + name + "\n", "p2 " + name + "\n"}
				oldStack[rel], newStack[rel] = aFile(conf[rel][0]), aFile(conf[rel][1])
			case "new":
				mine[rel] = aFile("u0 " + name + "\n")
			case "edit":
				oldStack[rel], newStack[rel] = aFile("s "+name+"\n"), aFile("s "+name+"\n")
				mine[rel] = aFile("u0 " + name + "\n")
			case "editd", "beside":
				oldStack[rel], newStack[rel] = aFile("s1 "+name+"\n"), aFile("s2 "+name+"\n")
				mine[rel] = aFile("u0 " + name + "\n")
			case "linkfile":
				oldStack[rel], newStack[rel] = aFile("s "+name+"\n"), aFile("s "+name+"\n")
				oldStack["etc/mxt/"+name], newStack["etc/mxt/"+name] = aFile("t\n"), aFile("t\n")
				mine[rel] = aLink("../mxt/" + name)
			case "link":
				oldStack["etc/mxt/"+name], newStack["etc/mxt/"+name] = aFile("t\n"), aFile("t\n")
				mine[rel] = aLink("../mxt/" + name)
			case "link2":
				mine[rel] = aLink("/opt/mxu/" + name)
			}
			switch n := mine[rel]; n.kind {
			case 'f':
				p.v0 = "f:" + n.body
			case 'l':
				p.v0 = "l:" + n.body
			}
			if p.also != nil {
				p.v0 = ""
			}
			if k == "beside" {
				// The script acts on the new stack's version beside the user's, which is a path of the matrix too.
				paths = append(paths, mxPath{rel: rel, v0: p.v0, script: "none"}, mxPath{rel: rel + ".dpkg-dist", script: s})
			} else {
				paths = append(paths, p)
				if k == "editd" {
					paths = append(paths, mxPath{rel: rel + ".dpkg-dist", script: "none"})
				}
			}
		}
	}
	// The files that both write: the user's lines, and the new stack has another environment.
	oldStack["etc/nix/nix.conf"], newStack["etc/nix/nix.conf"] = aFile("sandbox = true\n"), aFile("sandbox = true\n")
	newStack["etc/environment"] = aFile("PATH=/usr/bin:/bin\n")
	for rel, s := range mxMixed {
		body := map[string]string{
			"etc/hosts": "127.0.0.1 localhost\n10.0.0.1 db\n", "etc/environment": "PATH=/usr/bin\nEDITOR=vi\n",
			"etc/fstab": "# devvm\n/dev/vdb /srv ext4 defaults 0 2\n", "etc/nix/nix.conf": "sandbox = true\nmax-jobs = 4\n",
		}[rel]
		mine[rel] = aFile(body)
		paths = append(paths, mxPath{rel: rel, v0: "f:" + body, script: s})
	}
	// Lima's boot writes its own lines in the new system's hosts, which the user's go with.
	vm.made["etc/hosts"] = aFile(vm.stack["etc/hosts"].body + mxMachine)
	paths = append(paths, mxPath{rel: "etc/environment.dpkg-dist", script: "none"})
	for _, p := range paths {
		if p.script != "none" {
			debs[p.script[1]-'1'].Script[p.rel] = map[byte]string{'w': "write", 'r': "replace", 'd': "delete"}[p.script[0]]
		}
	}
	// mxs, the stacks' package of the files of settings.
	stackPackage := func(version string, at int) (string, string) {
		entry, list := "Package: mxs\nStatus: install ok installed\nArchitecture: all\nVersion: "+version+"\nConffiles:\n", "/.\n/etc\n/etc/mx\n"
		for _, rel := range slices.Sorted(maps.Keys(conf)) {
			entry += " /" + rel + " " + md5Of(conf[rel][at]) + "\n"
			list += "/" + rel + "\n"
		}
		return entry + "\n", list
	}
	for i, f := range []*forest{&vm.old, &vm.stack} {
		entry, list := stackPackage(strconv.Itoa(i+1), i)
		more := map[int]forest{0: oldStack, 1: newStack}[i].with(forest{
			"var/lib/dpkg/status":        aFile((*f)["var/lib/dpkg/status"].body + entry),
			"var/lib/dpkg/info/mxs.list": aFile(list),
		})
		*f = f.with(more)
	}
	// The VM's own status has a, b and c too, beside the old stack's packages.
	status := vm.old["var/lib/dpkg/status"].body
	for _, d := range debs {
		files, entry := ofPackage(d)
		mine = mine.with(files)
		status += entry
	}
	mine["var/lib/dpkg/status"] = aFile(status)
	vm.changed = vm.changed.with(mine).with(after)
	return vm, paths, debs
}

// mxRuns is the archive of each run: the packages that wait can't be
// downloaded yet.
func mxRuns(debs [3]deb) [3][]deb {
	var runs [3][]deb
	for r := range 3 {
		for i, d := range debs {
			d.Unfetched = i > r
			runs[r] = append(runs[r], d)
		}
	}
	return runs
}

// repr is what's at a path below a root: f: and a file's contents, l: and
// where a link leads, d for a folder, or "" for nothing. A mode isn't a
// version, as the record of /etc holds none: a file whose mode alone the
// user changed holds the stack's contents, which count as theirs too.
func repr(root, rel string) string {
	p := filepath.Join(root, rel)
	fi, err := os.Lstat(p)
	switch {
	case err != nil:
		return ""
	case fi.Mode()&fs.ModeSymlink != 0:
		to, _ := os.Readlink(p)
		return "l:" + to
	case fi.Mode().IsRegular():
		b, _ := os.ReadFile(p) //nolint:gosec // G304: the harness's own root
		return "f:" + string(b)
	case fi.IsDir():
		return "d"
	}
	return "o"
}

// mxMachine is what Lima's boot writes in the new system's /etc/hosts.
const mxMachine = "#LIMA-START\n192.168.5.2\thost.lima.internal\n#LIMA-END\n"

// contentOf is what a file's version holds, and whether it's a file's.
func contentOf(v string) (string, bool) {
	return strings.CutPrefix(v, "f:")
}

// mxKey is a version as the matrix tells them apart: in a file that both the
// user and the machine write, the user's lines alone.
func mxKey(rel, v string) string {
	c, ok := contentOf(v)
	if _, mixed := mxMixed[rel]; !mixed || !ok {
		return v
	}
	return strings.TrimSuffix(v, c) + strings.ReplaceAll(c, mxMachine, "")
}

// mxOracle is what the test knows of each path: every version that was
// ever the user's, and those that must still be somewhere, as the user
// didn't replace them in place.
type mxOracle struct {
	all, req map[string]map[string]bool
}

func newOracle(paths []mxPath) *mxOracle {
	o := &mxOracle{map[string]map[string]bool{}, map[string]map[string]bool{}}
	for _, p := range paths {
		o.all[p.rel], o.req[p.rel] = map[string]bool{}, map[string]bool{}
		if v := mxKey(p.rel, p.v0); v != "" {
			o.all[p.rel][v], o.req[p.rel][v] = true, true
		}
		for _, v := range p.also {
			o.all[p.rel][v] = true
		}
	}
	return o
}

func (o *mxOracle) clone() *mxOracle {
	c := &mxOracle{map[string]map[string]bool{}, map[string]map[string]bool{}}
	for p := range o.all {
		c.all[p], c.req[p] = maps.Clone(o.all[p]), maps.Clone(o.req[p])
	}
	return c
}

// act does action to every path of c, as the user, and notes what's theirs
// now. tag makes each version that the user writes their own.
func (o *mxOracle) act(t *testing.T, c *carrier, paths []mxPath, action, tag string) {
	t.Helper()
	m := readMarks(c.dir)
	for _, p := range paths {
		at := filepath.Join(c.root, p.rel)
		cur := repr(c.root, p.rel)
		var next string
		switch action {
		case "none":
			continue
		case "file":
			next = "f:" + tag + " " + p.rel + "\n"
			if p.big {
				next = "f:" + mxPad(tag+" "+p.rel)
			}
		case "link":
			next = "l:/opt/mxu/" + tag + "/" + p.rel
		case "delete":
			if cur == "" {
				continue
			}
		case "stack":
			next = repr(filepath.Join(c.root, carryLowers), p.rel)
		case "plan":
			next = p.v0
		}
		if (action == "stack" || action == "plan") && (next == "" || next == cur) {
			continue
		}
		// What the user replaces in its place is gone by their hand, and needn't be anywhere.
		delete(o.req[p.rel], mxKey(p.rel, cur))
		if cur != "" {
			must(t, m.remove(at))
		}
		must(t, os.MkdirAll(filepath.Dir(at), 0o755)) //nolint:gosec // G301: as the user's
		if c, ok := contentOf(next); ok {
			must(t, os.WriteFile(at, []byte(c), 0o644)) //nolint:gosec // G306: as the user's
		} else if to, ok := strings.CutPrefix(next, "l:"); ok {
			must(t, os.Symlink(to, at))
		}
		if next != "" {
			next = mxKey(p.rel, repr(c.root, p.rel))
			o.all[p.rel][next], o.req[p.rel][next] = true, true
		}
	}
	m.write(c.dir)
}

// The carry's own copies at a stop, below the root, by the prefix of the
// path that each has: the old system, what goes in place, /etc as the
// scripts found it, what goes aside, and carried itself.
var mxCopies = []string{carryPrevious, carryMove + "/carry/in", carryMove + "/carry", carryAside + "/.devvm-carry"} //nolint:gochecknoglobals // a table that nothing changes

// atStop checks that each version of the user's is in place, aside below
// carried, or in a copy of the carry's own.
func (o *mxOracle) atStop(t *testing.T, root string, paths []mxPath) {
	t.Helper()
	since, _ := filepath.Glob(filepath.Join(root, carryMove, "carry/since/*"))
	for _, p := range paths {
		found := map[string]bool{}
		at := func(top, rel string) { found[mxKey(p.rel, repr(top, rel))] = true }
		at(root, p.rel)
		at(filepath.Join(root, carryLowers), p.rel)
		for _, c := range mxCopies {
			at(filepath.Join(root, c), p.rel)
		}
		for _, s := range since {
			if !strings.HasSuffix(s, ".tmp") {
				at(s, p.rel)
			}
		}
		for _, n := range asideNames(root, p.rel) {
			at(root, n)
		}
		for v := range o.req[p.rel] {
			if !found[v] {
				t.Errorf("at the stop, %s's version %q is nowhere", p.rel, v)
			}
		}
	}
}

// surely checks that whatever the carry's records say is the user's for
// sure is a version of theirs, as what the report names so comes from them:
// the record of /etc, and the list that keeps what's in S/etc. A file too
// big to hash says nothing either way.
func (o *mxOracle) surely(t *testing.T, root, when string) {
	t.Helper()
	sums := map[string]map[string]bool{}
	for p, all := range o.all {
		sums["./"+p] = map[string]bool{}
		for v := range all {
			if c, ok := contentOf(v); ok {
				// What the plan puts together of the user's lines and the machine's.
				for _, s := range []string{c, c + mxMachine} {
					sums["./"+p][fmt.Sprintf("%x", sha256.Sum256([]byte(s)))] = true
				}
			} else if to, ok := strings.CutPrefix(v, "l:"); ok {
				sums["./"+p]["->"+to] = true
			}
		}
	}
	st := filepath.Join(root, carryMove, "carry")
	read := func(f string) string { b, _ := os.ReadFile(filepath.Join(st, f)); return string(b) } //nolint:gosec // G304: the harness's own root
	for l := range strings.Lines(read("etc.rec")) {
		f := strings.Split(strings.TrimSuffix(l, "\n"), "\t")
		if len(f) == 3 && f[1] == "mine" && sums[f[2]] != nil && f[0] != "none" && f[0] != "big" && !sums[f[2]][f[0]] {
			t.Errorf("%s, the record has %s as the user's, and it's no version of theirs", when, f[2])
		}
	}
	for l := range strings.Lines(read("etc.list")) {
		f := strings.Split(strings.TrimSuffix(l, "\n"), "\t")
		if p := strings.TrimPrefix(f[len(f)-1], "./"); len(f) == 2 && f[0] == "mine" && o.all[p] != nil {
			if v := mxKey(p, repr(st, f[1])); v != "" && !o.all[p][v] {
				t.Errorf("%s, the list before the scripts has %s as the user's, and /etc as they found it has %q", when, f[1], v)
			}
		}
	}
}

// asideNames are the paths below the root of what's aside as rel: by its
// name, or a number after it.
func asideNames(root, rel string) []string {
	var out []string
	for i := 0; ; i++ {
		n := carryAside + "/" + rel
		if i > 0 {
			n += "." + strconv.Itoa(i)
		}
		if _, err := os.Lstat(filepath.Join(root, n)); err != nil {
			return out
		}
		out = append(out, n)
	}
}

// atEnd checks the carry's end: each version that's the user's is in place,
// as the new stack has it, or aside, each copy aside is named, and the
// report says that one is the user's for sure only of a version that was.
func (o *mxOracle) atEnd(t *testing.T, c *carrier, paths []mxPath) {
	t.Helper()
	report := c.report(t)
	// Where lay put a copy beside an earlier one, the report says so of its path.
	laid := map[string][]string{}
	claimed := map[string]bool{}
	var lines []string
	for l := range strings.Lines(report) {
		l = strings.TrimSuffix(l, "\n")
		p, rest, ok := strings.Cut(l, ": it's /"+carryAside+"/")
		if to, isLay := strings.CutSuffix(rest, ", as an earlier one was in its place"); ok && isLay {
			laid[strings.TrimPrefix(p, "/")] = append(laid[strings.TrimPrefix(p, "/")], carryAside+"/"+to)
			claimed[carryAside+"/"+to] = true
			continue
		}
		lines = append(lines, l)
	}
	names := mxNames(c.root, paths)
	// Every copy aside is of a path: by its own name, or by the line that lay wrote.
	var aside []string
	for _, d := range []string{"etc/mx", "etc"} {
		in, _ := os.ReadDir(filepath.Join(c.root, carryAside, d))
		for _, e := range in {
			if n := d + "/" + e.Name(); !e.IsDir() && (d == "etc/mx" || slices.ContainsFunc(slices.Collect(maps.Keys(mxMixed)), func(m string) bool { return strings.HasPrefix(n, m) })) {
				aside = append(aside, n)
			}
		}
	}
	if in, _ := filepath.Glob(filepath.Join(c.root, carryAside, "etc/nix/nix.conf*")); len(in) > 0 {
		for _, n := range in {
			aside = append(aside, strings.TrimPrefix(n, filepath.Join(c.root, carryAside)+"/"))
		}
	}
	for _, n := range aside {
		if !claimed[carryAside+"/"+n] && !slices.Contains(names, n) {
			t.Errorf("%s is aside, and no line says of which path", carryAside+"/"+n)
		}
	}
	shipped := map[string]string{}
	for _, p := range paths {
		shipped[p.rel] = p.shipped
	}
	for _, p := range names {
		copies := laid[p]
		if own := carryAside + "/" + p; !claimed[own] && repr(c.root, own) != "" {
			copies = append(copies, own)
		}
		// A version as the new stack has it, or as a package ships it, holds nothing that's only the user's.
		have := map[string]bool{mxKey(p, repr(c.root, p)): true, mxKey(p, repr(filepath.Join(c.root, carryLowers), p)): true}
		if shipped[p] != "" {
			have[shipped[p]] = true
		}
		users := 0
		for _, n := range copies {
			v := mxKey(p, repr(c.root, n))
			have[v] = true
			if o.all[p][v] {
				users++
			}
		}
		for v := range o.req[p] {
			if !have[v] {
				t.Errorf("%s: the user's version %q is lost: it's %q, aside %q", p, v, repr(c.root, p), copies)
			}
		}
		named, sure := 0, 0
		for _, l := range lines {
			if strings.HasPrefix(l, "/"+p+": ") && strings.Contains(l, "/var/lib/devvm/carried") {
				named++
				if !strings.Contains(l, "may be yours") {
					sure++
				}
			}
		}
		// A copy by another name is named by lay's line, and the line that says why can be one for both, as the
		// report has each line once.
		if len(copies) > 0 && named == 0 {
			t.Errorf("%s: %q are aside, and no line says why", p, copies)
		}
		// Which copy each line is of, the report doesn't say, so surely checks the records that the lines come from.
		if sure > 0 && users == 0 {
			t.Errorf("%s: %d lines say that it's the user's for sure, and none of its copies aside, %q, is the user's", p, sure, copies)
		}
	}
	if t.Failed() {
		t.Log("the report:\n" + report)
	}
}

// mxNames are the matrix's paths, and any other that's in their folders in
// place or aside, such as a second .dpkg-dist.
func mxNames(root string, paths []mxPath) []string {
	names := map[string]bool{}
	for _, p := range paths {
		names[p.rel] = true
	}
	for _, d := range []string{"etc/mx", carryAside + "/etc/mx"} {
		in, _ := os.ReadDir(filepath.Join(root, d))
		for _, e := range in {
			n := "etc/mx/" + e.Name()
			if !names[n] && !aNumbered(names, n) {
				names[n] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(names))
}

// aNumbered says whether n is a name that lay gives a copy of one of names.
func aNumbered(names map[string]bool, n string) bool {
	i := strings.LastIndex(n, ".")
	if _, err := strconv.Atoi(n[i+1:]); i < 0 || err != nil {
		return false
	}
	return names[n[:i]] || aNumbered(names, n[:i])
}

// mxSnapshot makes a stop's copy of c at at, as a stop does.
func mxSnapshot(t *testing.T, c *carrier, at string) {
	t.Helper()
	must(t, writeSnapshot(c.root, at+".tar"))
	must(t, copyMarks(c.dir, at))
}

// mxRestore puts the stop snap of another carrier's in c's place, with
// that one's root's path as c's in every file and mark.
func mxRestore(t *testing.T, c, from *carrier, snap string) {
	t.Helper()
	unpackStop(t, c, snap)
	old, now := []byte(from.root), []byte(c.root)
	must(t, filepath.WalkDir(c.root, func(p string, e fs.DirEntry, err error) error {
		if err != nil || !e.Type().IsRegular() {
			return err
		}
		b, err := os.ReadFile(p) //nolint:gosec // G304: the harness's own root
		if err != nil || !strings.Contains(string(b), from.root) {
			return err
		}
		fi, err := e.Info()
		if err != nil {
			return err
		}
		if err := exectest.WriteFile(p, []byte(strings.ReplaceAll(string(b), string(old), string(now))), fi.Mode().Perm()); err != nil {
			return err
		}
		return os.Chtimes(p, fi.ModTime(), fi.ModTime()) //nolint:gosec // G122: the test's own copy, which nothing else changes
	}))
	b, err := os.ReadFile(snap + ".marks") //nolint:gosec // G304: the harness's own file
	must(t, err)
	must(t, os.WriteFile(filepath.Join(c.dir, "marks"), []byte(strings.ReplaceAll(string(b), from.root, c.root)), 0o600))
	redate(t, c)
}

// marksAt is the carry's own files at a stop, for a failure's log.
func marksAt(t *testing.T, snap string) string {
	t.Helper()
	return digestStop(t, snap).marks
}

// carryRecordsEnv names a folder where the mv fake keeps a copy of each
// record of /etc that it puts in place (carryMv): recs/N, N counting up,
// with the record at its path below the root, which mxRecordsSurely checks.
const carryRecordsEnv = "DEVVM_CARRY_RECORDS"

// mxRecordsSurely checks surely on every record that run r put in place,
// then deletes their copies: a stop can come right after any of them, so
// this checks every such stop without collecting it.
func mxRecordsSurely(t *testing.T, c *carrier, o *mxOracle, r int) {
	t.Helper()
	recs := filepath.Join(c.dir, "recs")
	in, err := os.ReadDir(recs)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	must(t, err)
	slices.SortFunc(in, func(a, b fs.DirEntry) int {
		x, _ := strconv.Atoi(a.Name())
		y, _ := strconv.Atoi(b.Name())
		return x - y
	})
	for _, d := range in {
		o.surely(t, filepath.Join(recs, d.Name()), fmt.Sprintf("as run %d put its record %s in place", r+1, d.Name()))
	}
	must(t, os.RemoveAll(recs))
}

// mxCase is where the matrix stops: in which run, after what the user did
// between the runs before, whether the record of /etc was gone at the run's
// start, and whether the last run gives up on c, as devvm update
// --carry-done has it do.
type mxCase struct {
	run      int    // 0, 1 or 2
	between  string // the user's action before the run, an mxActions
	unrecord bool   // the record is gone at the run's start
	close    bool
}

// mxRun runs c's carry once, as run r of the matrix, and checks how it ends:
// the last one whole, with nothing of its own left, also when it gives up.
func mxRun(t *testing.T, c *carrier, debs [3]deb, r int, closing bool) {
	t.Helper()
	switch {
	case closing:
		c.archive(t, mxRuns(debs)[max(r-1, 0)]...)
		c.whole(t, "close")
		return
	case r == 2:
		c.archive(t, mxRuns(debs)[r]...)
		c.whole(t)
		return
	}
	c.archive(t, mxRuns(debs)[r]...)
	out, code := c.carry(t)
	if want := fmt.Sprintf("\ndevvm-carry waiting %d\n", 2-r); code != 0 || !strings.Contains(out, want) || !strings.HasSuffix(out, "\ndevvm-carry done\n") {
		t.Fatalf("run %d: exit %d:\n%s", r+1, code, out)
	}
}

// mxBeforeScripts has c's carry's sync keep, in c's folder surely, what a run's
// packages' scripts go by as they begin: the record of /etc, the list of the
// user's files and /etc as the run found it, the first time each run marks
// that its scripts have begun.
func mxBeforeScripts(t *testing.T, c *carrier) {
	t.Helper()
	s, to := shellQuote(filepath.Join(c.root, carryMove, "carry")), shellQuote(filepath.Join(c.dir, "surely", carryMove, "carry"))
	c.fake(t, "sync", `if [ -f `+s+`/scripts ] && [ -f `+s+`/etc.list ] && [ ! -e `+to+` ]; then
  /bin/mkdir -p `+to+` && /bin/cp -pPR `+s+`/etc.list `+s+`/etc `+to+`/ && { [ ! -f `+s+`/etc.rec ] || /bin/cp -p `+s+`/etc.rec `+to+`/; }
fi`)
}

// mxCombo is what happens at a stop: the user's action, and whether the
// record of /etc is gone.
type mxCombo struct {
	action   string
	unrecord bool
}

func mxCombos() []mxCombo {
	var out []mxCombo
	for _, a := range mxActions {
		out = append(out, mxCombo{a, false}, mxCombo{a, true})
	}
	return out
}

// mxMatrix is one set of stops: the matrix's VM, the carrier that ran to
// them, what the user had done by then, and which run it is.
type mxMatrix struct {
	vm    carryVM
	paths []mxPath
	debs  [3]deb
	c     *carrier
	o     *mxOracle
	run   int
	close bool          // the last run gives up on c
	gate  chan struct{} // how many may collect stops at once, as each keeps a copy of the VM at every stop
}

// mxCarrier is a carrier of the matrix's VM, which hashes no file over mxBig,
// and whose mv fake keeps a copy of each record of /etc it puts in place
// (carryRecordsEnv).
func mxCarrier(t *testing.T, vm carryVM) *carrier {
	t.Helper()
	c := newCarrier(t, vm)
	c.env = append(c.env, "DEVVM_CARRY_BIG="+mxBig, carryRecordsEnv+"="+c.dir)
	return c
}

// collect runs m's run to its end, stopping before each command, and
// returns the stops that differ, with one at the end when a run comes
// after it, and each one's digests. It logs u's group line.
func (m *mxMatrix) collect(t *testing.T, u *stopUnits) ([]string, map[string]stopDigest) {
	t.Helper()
	m.gate <- struct{}{}
	defer func() { <-m.gate }()
	var more []string
	if m.close {
		m.c.archive(t, mxRuns(m.debs)[max(m.run-1, 0)]...)
		more = []string{"close"}
	} else {
		m.c.archive(t, mxRuns(m.debs)[m.run]...)
	}
	must(t, os.WriteFile(filepath.Join(m.c.dir, stopsInWrites), nil, 0o600))
	start := time.Now()
	stops, _ := stopsOf(t, u, m.c, "", 1, more...)
	took := time.Since(start)
	// The records of the run that stopped are its own, which no case checks.
	must(t, os.RemoveAll(filepath.Join(m.c.dir, "recs")))
	digests := u.digests
	if m.run < 2 && !m.close {
		end := filepath.Join(m.c.dir, "snaps", "end")
		mxSnapshot(t, m.c, end)
		stops = append(stops, end)
		digests[end] = digestStop(t, end)
	}
	seen, distinct := map[string]bool{}, []string{}
	for _, s := range stops {
		if d := digests[s].state; !seen[d] {
			seen[d] = true
			distinct = append(distinct, s)
		} else {
			must(t, os.Remove(s+".tar"))
		}
	}
	t.Logf("%d stops, %d distinct, the run with its stops took %s", len(stops), len(distinct), took)
	u.collected(t, unitCollection)
	return distinct, digests
}

// test goes on from each stop of m's to the carry's end, with what the user
// and the record do at the stop, each of the combos that pick lets through,
// and checks the end. The cases go in turn in mxParts parts, each a subtest
// and a unit of its own.
func (m *mxMatrix) test(t *testing.T, stops []string, pick func(stop, combo int) bool) {
	t.Helper()
	for p := range mxParts {
		t.Run(fmt.Sprintf("part%d", p+1), func(t *testing.T) {
			t.Parallel()
			stopCaseOf(t, true).whole(t)
			picked := 0
			m.cases(t, stops, func(stop, combo int) bool {
				if !pick(stop, combo) {
					return false
				}
				picked++
				return (picked-1)%mxParts == p
			})
		})
	}
}

// cases is test's cases of one part, those that pick lets through.
func (m *mxMatrix) cases(t *testing.T, stops []string, pick func(stop, combo int) bool) {
	t.Helper()
	combos := mxCombos()
	for j, s := range stops {
		for k, combo := range combos {
			if !pick(j, k) {
				continue
			}
			t.Run(fmt.Sprintf("%s-%s-%t", filepath.Base(s), combo.action, combo.unrecord), func(t *testing.T) {
				t.Parallel()
				w := mxCarrier(t, m.vm)
				mxRestore(t, w, m.c, s)
				o := m.o.clone()
				o.atStop(t, w.root, m.paths)
				o.surely(t, w.root, "at the stop")
				if combo.unrecord {
					_ = os.Remove(filepath.Join(w.root, carryMove, "carry/etc.rec"))
				}
				o.act(t, w, m.paths, combo.action, "stop")
				mxBeforeScripts(t, w)
				last := 2
				if m.close {
					last = m.run
				}
				for r := m.run; r <= last; r++ {
					if r > m.run || filepath.Base(s) != "end" {
						mxRun(t, w, m.debs, r, m.close && r == last)
						o.surely(t, w.root, fmt.Sprintf("after run %d", r+1))
						mxRecordsSurely(t, w, o, r)
						if seen := filepath.Join(w.dir, "surely"); repr(seen, "") != "" {
							o.surely(t, seen, fmt.Sprintf("as run %d's scripts began", r+1))
							must(t, os.RemoveAll(seen))
						}
					}
				}
				o.atEnd(t, w, m.paths)
				w.everyKind(t)
				if t.Failed() {
					t.Logf("it stopped before %s with %s", strings.TrimSpace(m.c.read(t, "../snaps/"+filepath.Base(s)+".command")), marksAt(t, s))
				}
			})
		}
	}
}

// phases are the first stop of each set of the carry's own marks: where a
// second stop can find the user's work flagged otherwise.
func phases(stops []string, digests map[string]stopDigest) []string {
	marks := regexp.MustCompile(`^(carry\.running|carry\.done|carry/(planned|etc\.rec|staged|did\..*|scripts|etc|etc\.list|since|installing|unplaced|keeping|displaced|late\.ready|resolved|ended|later|state|links))$`)
	seen, out := map[string]bool{}, []string{}
	for _, s := range stops {
		if filepath.Base(s) == "end" {
			continue
		}
		var key []string
		for m := range strings.FieldsSeq(digests[s].marks) {
			if marks.MatchString(m) {
				key = append(key, m)
			}
		}
		if k := strings.Join(key, " "); !seen[k] {
			seen[k] = true
			out = append(out, s)
		}
	}
	return out
}

// mxSecondStops are the places in phases, of which there are count, of the
// second stops of the matrix's run u: every one in full, and by default every
// eighth. Under a shard, the units file's are what every shard knows the
// second stops by, before any collects, so a run whose phases give others
// fails, saying to run weigh. Unsharded, they're the run's own, and a
// difference from the file is only logged: a mutant that moves a mark
// changes them, and only the oracle may fail a mutant's run, while
// scripts/carry-shards.sh gate still fails on the units that ran.
func mxSecondStops(t *testing.T, u *stopUnits, count int) []int {
	t.Helper()
	var got []int
	for i := range count {
		if u.run.full || i%8 == 0 {
			got = append(got, i)
		}
	}
	if listed := u.secondStops(); !u.run.full && !slices.Equal(got, listed) {
		if u.run.n > 0 {
			t.Fatalf("the carry's phases changed: run scripts/carry-shards.sh weigh (the units file has the second stops then-p%v, and this run's phases give then-p%v)", listed, got)
		}
		t.Logf("this run's phases give the second stops then-p%v, and the units file has then-p%v, so scripts/carry-shards.sh gate fails until weigh writes the file again", got, listed)
	}
	return got
}

func TestCarryMatrix(t *testing.T) {
	t.Parallel()
	if carryReal() {
		skiptest.Skip(t, skiptest.ReplacedByReal(carryRealEnv), "the matrix proves the carry's rules, which its fakes run as the real tools do; the other cases check the tools")
	}
	if runtime.GOOS != "linux" {
		skiptest.Skip(t, skiptest.GuestOffLinux(), "the carry runs in Linux VMs alone. Elsewhere the matrix has no stops before a redirected write, which need /proc, and runs the script with the host's own tools, so a Linux host's gate proves it; a Mac also starts its processes too slowly for it to end within the gate's time")
	}
	// Its units are its runs' parts and their second stops' (mxParts).
	stopCaseOf(t, true)
	full := os.Getenv(carryMatrixEnv) != ""
	// By default every fourth stop has one of the combos in turn, and a second stop comes after every eighth set
	// of the carry's marks, every twelfth of them, so the gate stays within its time. In full, every stop has them
	// all, and a second stop comes after every set, every third of them, with one combo in turn.
	every := func(stop, combo int) bool { return full || stop%4 == 0 && combo == stop/4%len(mxCombos()) }
	gate := make(chan struct{}, 4)
	for _, mc := range []mxCase{
		{run: 0, between: "none"},
		{run: 1, between: "none"},
		{run: 1, between: "file"},
		{run: 1, between: "none", unrecord: true},
		{run: 2, between: "none"},
		{run: 1, between: "none", close: true},
		{run: 2, between: "none", close: true},
	} {
		name := fmt.Sprintf("run%d-%s", mc.run+1, mc.between)
		if mc.unrecord {
			name += "-unrecorded"
		}
		if mc.close {
			name += "-close"
		}
		seconds := mc.between == "none" && !mc.unrecord && mc.run < 2 && !mc.close
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			// Collecting the stops is much of its time, so it's skipped in a shard with none of its parts or its
			// second stops', whose names the units file has by their places in phases.
			u := stopCaseOf(t, true)
			vm, paths, debs := mxVM()
			m := &mxMatrix{vm: vm, paths: paths, debs: debs, c: mxCarrier(t, vm), o: newOracle(paths), run: mc.run, close: mc.close, gate: gate}
			for r := range mc.run {
				mxRun(t, m.c, debs, r, false)
			}
			if mc.run > 0 {
				m.o.act(t, m.c, paths, mc.between, "between")
				if mc.unrecord {
					must(t, os.Remove(filepath.Join(m.c.root, carryMove, "carry/etc.rec")))
				}
			} else {
				must(t, os.WriteFile(filepath.Join(m.c.dir, stopsInThePlan), nil, 0o600))
			}
			stops, digests := m.collect(t, u)
			m.test(t, stops, every)
			if !seconds {
				return
			}
			// A second stop, in the run that goes on once the user has written every path at the first.
			ps := phases(stops, digests)
			for _, i := range mxSecondStops(t, u, len(ps)) {
				s := ps[i]
				t.Run(fmt.Sprintf("then-p%d", i), func(t *testing.T) {
					t.Parallel()
					// Collecting its stops is much of its time, so it's skipped in a shard with none of its parts.
					nu := stopCaseOf(t, true)
					n := &mxMatrix{vm: vm, paths: paths, debs: debs, c: mxCarrier(t, vm), o: m.o.clone(), run: mc.run, close: mc.close, gate: gate}
					mxRestore(t, n.c, m.c, s)
					if mc.run == 0 {
						must(t, os.WriteFile(filepath.Join(n.c.dir, stopsInThePlan), nil, 0o600))
					}
					// In full, the first stop has each action and the record gone in turn too.
					first := mxCombo{action: "file"}
					if full {
						first = mxCombos()[(2+i)%len(mxCombos())]
					}
					if first.unrecord {
						_ = os.Remove(filepath.Join(n.c.root, carryMove, "carry/etc.rec"))
					}
					n.o.act(t, n.c, paths, first.action, "first")
					second, _ := n.collect(t, nu)
					n.test(t, second, func(stop, combo int) bool {
						return stop%map[bool]int{false: 12, true: 3}[full] == 0 && combo == (stop+i)%len(mxCombos())
					})
				})
			}
		})
	}
}
