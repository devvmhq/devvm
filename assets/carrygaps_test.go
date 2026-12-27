package assets

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The cases of what the carry's mutation run found that no test reached:
// each makes the one thing happen that a line of carry.sh is there for.

// afterPlan has hook, a sh script with $T and $R, run once, at the first mv
// once the plan is done: what the new system does while the carry runs.
func afterPlan(t *testing.T, c *carrier, hook string) {
	t.Helper()
	mv := c.behind(t, "mv")
	c.fake(t, "mv", `if [ -e "$R/`+carryMove+`/carry/planned" ] && [ ! -e "$T/hooked" ]; then
  : > "$T/hooked"
  `+hook+`
fi
exec `+mv+` "$@"`)
}

// stopAtSync is a run that ends at its first sync once path is there below the
// root, as a sync that fails ends it, and the next run goes on from there.
func stopAtSync(t *testing.T, c *carrier, path string) {
	t.Helper()
	stop := filepath.Join(c.dir, "stop")
	if _, err := os.Stat(filepath.Join(c.dir, "syncs")); err != nil {
		sync := c.behind(t, "sync")
		c.fake(t, "sync", `[ ! -e "$T/stop" ] || [ ! -e "$R/$(/bin/cat "$T/stop")" ] || exit 1
exec `+sync+` "$@"`)
		must(t, os.WriteFile(filepath.Join(c.dir, "syncs"), nil, 0o600))
	}
	must(t, os.WriteFile(stop, []byte(path), 0o600))
	if out, code := c.carry(t); code == 0 || c.at(t, path) == "" {
		t.Fatalf("the carry wasn't stopped at the sync after %s, exit %d:\n%s", path, code, out)
	}
	must(t, os.Remove(stop))
}

// waitOnce is a run whose sources don't answer and whose archive has none of
// the packages yet, which leaves n waiting, so the next one is a later run.
func waitOnce(t *testing.T, c *carrier, n int) {
	t.Helper()
	must(t, os.WriteFile(filepath.Join(c.dir, updateFile), []byte(offline), 0o600))
	if out, code := c.carry(t); code != 0 || !strings.Contains(out, "\ndevvm-carry waiting "+strconv.Itoa(n)+"\n") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	must(t, os.Remove(filepath.Join(c.dir, updateFile)))
}

// The report's line for a file that found one of the new system's own in its
// place names the copy's place below carried: beside an earlier carry's copy,
// or in a folder beside one that isn't the carry's to add to, and also when
// the run stopped just before the copy went there, or just after.
func TestCarryLateNamesItsPlace(t *testing.T) {
	t.Parallel()
	beside := forest{"opt": aDir().mode(0o700), "opt/a": aFile("earlier")}
	for name, tc := range map[string]struct {
		carried     forest
		stop, place string
	}{
		"beside an earlier copy":           {beside, "", "opt/a.1"},
		"in a folder beside a whole one":   {forest{"opt": aDir().mode(0o755), "opt/b": aFile("earlier")}, "", "opt.1/a"},
		"alone":                            {nil, "", "opt/a"},
		"stopped before the copy is there": {beside, carryMove + "/carry/late.place", "opt/a.1"},
		"stopped after the copy is there":  {beside, carryAside + "/opt/a.1", "opt/a.1"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newCarrier(t, movedVM(forest{"opt/a": aFile("mine")}))
			c.plant(t, carryAside, tc.carried)
			afterPlan(t, c, `echo new > "$R/opt/a"`)
			if tc.stop != "" {
				stopAtSync(t, c, tc.stop)
			}
			c.whole(t)
			c.everyKind(t)
			if got := c.at(t, carryAside+"/"+tc.place); got != "f 644 0:0 mine" {
				t.Errorf("%s aside is %q", tc.place, got)
			}
			var lines []string
			for l := range strings.Lines(c.report(t)) {
				if strings.Contains(l, "made something of its own there since") {
					lines = append(lines, l)
				}
			}
			want := "/opt/a: the new system has made something of its own there since, so yours is in /var/lib/devvm/carried/" + tc.place + "\n"
			if len(lines) != 1 || lines[0] != want {
				t.Errorf("the report has %q, want %q", lines, want)
			}
		})
	}
}

// A run that ends as it writes a late copy's place leaves the copy where it
// was, so the next one still names the copy.
func TestCarryLatePlaceCut(t *testing.T) {
	t.Parallel()
	c := newCarrier(t, movedVM(forest{"opt/a": aFile("mine")}))
	c.plant(t, carryAside, forest{"opt": aDir().mode(0o700), "opt/a": aFile("earlier")})
	afterPlan(t, c, `echo new > "$R/opt/a"`)
	paste := c.behind(t, "paste")
	c.fake(t, "paste", `if [ -e "$R/`+carryMove+`/carry/late.ready" ] && [ ! -e "$T/cut" ]; then : > "$T/cut"; exit 1; fi
exec `+paste+` "$@"`)
	if out, code := c.carry(t); code == 0 {
		t.Fatalf("the carry wasn't stopped:\n%s", out)
	}
	c.whole(t)
	c.everyKind(t)
	if got := c.at(t, carryAside+"/opt/a.1"); got != "f 644 0:0 mine" {
		t.Errorf("opt/a.1 aside is %q", got)
	}
	c.say(t, "/opt/a: the new system has made something of its own there since, so yours is in /var/lib/devvm/carried/opt/a.1")
}

// A folder that goes aside keeps its time when one inside it is copied after
// it, by itself, as one with another overlay's marks or a redirect is.
func TestCarryAsideFolderTimes(t *testing.T) {
	t.Parallel()
	for name, value := range map[string]string{"trusted.overlay.redirect": "/srv/was", "trusted.overlay.overlay.opaque": "y"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			const dir = "srv/n/a dir"
			vm := movedVM(forest{
				dir: aDir(), dir + "/x": aFile("mine"), dir + "/in": aDir(), dir + "/in/marked": aDir().attr(name, value),
				dir + "/in/marked/y": aFile("mine"), dir + "/last": aDir(),
			})
			vm.stack = vm.stack.with(forest{"srv/n": aDir(), dir: aFile("the stack's")})
			c := newCarrier(t, vm)
			folders := []string{dir + "/in/marked", dir + "/in", dir + "/last", dir}
			was := time.Unix(1577934245, 0)
			for _, p := range folders {
				must(t, os.Chtimes(filepath.Join(c.root, carryPrevious, p), was, was))
			}
			c.whole(t)
			c.everyKind(t)
			for _, p := range folders {
				fi, err := os.Stat(filepath.Join(c.root, carryAside, p))
				must(t, err)
				if !fi.ModTime().Equal(was) {
					t.Errorf("%s aside is of %s, want %s", p, fi.ModTime(), was)
				}
			}
		})
	}
}

// Whatever goes aside keeps a folder's contents together in the list that
// tar copies, so each folder keeps its time (partedFrom): beside names that
// sort between a folder and what's in it, and one with the byte that list's
// order uses, both what the plan puts aside and what goes there late.
func TestCarryFoldersCopiedTogether(t *testing.T) {
	t.Parallel()
	for _, in := range []string{"srv/n", "opt"} {
		t.Run(in, func(t *testing.T) {
			t.Parallel()
			f := forest{}
			for _, n := range []string{"a", "a-b", "a.b", "a\x01c", "a\x02c", "a/x", "a/d-e", "a/d/y", "a/d\x01/y"} {
				f[in+"/dir/"+n] = aFile("mine")
			}
			for _, n := range []string{"", "/a", "/a/d", "/a/d\x01"} {
				f[in+"/dir"+n] = aDir()
			}
			vm := movedVM(f)
			vm.stack = vm.stack.with(forest{"srv/n": aDir(), "srv/n/dir": aFile("the stack's")})
			c := newCarrier(t, vm)
			afterPlan(t, c, `[ -e "$R/opt/dir" ] || echo new > "$R/opt/dir"`)
			c.whole(t)
			c.everyKind(t)
			for p, n := range f {
				if got := c.at(t, carryAside+"/"+p); got == "" || got[0] != n.kind {
					t.Errorf("%q aside is %q", p, got)
				}
			}
		})
	}
}

// A link that the user's new system put where a file that both write goes,
// after the plan, stays, and the user's lines are aside.
func TestCarryMixedLinkedAtSettle(t *testing.T) {
	t.Parallel()
	const hosts = "127.0.0.1 localhost\n10.0.0.1 db\n"
	c := newCarrier(t, movedVM(forest{"etc/hosts": aFile(hosts)}))
	afterPlan(t, c, `/bin/rm -f "$R/etc/hosts"; /bin/ln -s /srv/hosts "$R/etc/hosts"; printf '127.0.0.1 localhost\n' > "$R/srv/hosts"`)
	c.whole(t)
	c.everyKind(t)
	c.expect(t, map[string]expect{
		"etc/hosts": {"aside", "l 0:0 /srv/hosts", "f 644 0:0 " + hosts, "the new system has made something of its own there since"},
	})
}

// Root's Docker settings, where the new system's have more than devvm's
// proxy or the user's can't be read, stay the new system's, and the user's
// are aside.
func TestCarryDockerLoginNotMixed(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ old, now string }{
		"more than proxies": {`{"auths":{"x":{"auth":"y"}}}`, `{"proxies":{"default":{"httpProxy":"new"}},"credsStore":"pass"}`},
		"not JSON":          {`{"auths": hand-edited`, `{"proxies":{"default":{"httpProxy":"new"}}}`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			vm := movedVM(forest{"root/.docker/config.json": aFile(tc.old).mode(0o600)})
			vm.made = vm.made.with(forest{"root/.docker/config.json": aFile(tc.now).mode(0o600)})
			c := newCarrier(t, vm)
			c.lend(t, "jq")
			c.whole(t)
			c.everyKind(t)
			c.expect(t, map[string]expect{
				"root/.docker/config.json": {"aside", "f 600 0:0 " + tc.now, "f 600 0:0 " + tc.old, "the new system has made something of its own there since"},
			})
		})
	}
}

// What goes aside of dpkg's records joins none that an earlier move put
// there, and a package left with its settings alone is dpkg's.
func TestCarryAsideStatusSecondMove(t *testing.T) {
	t.Parallel()
	p := deb{Name: "p", Version: "1", Files: map[string]string{"usr/bin/p": "p"}}
	t.Run("an earlier move's", func(t *testing.T) {
		t.Parallel()
		const z = "Package: z\nStatus: install ok installed\nArchitecture: amd64\nVersion: 1\n"
		c := newCarrier(t, installedVM(nil, p))
		c.plant(t, carryAside, forest{
			"var": aDir().mode(0o700), "var/lib": aDir().mode(0o700), "var/lib/dpkg": aDir().mode(0o700), "var/lib/dpkg/status": aFile(z),
		})
		c.whole(t)
		c.everyKind(t)
		c.expect(t, map[string]expect{"usr/bin/p": {kind: "aside", aside: "f 755 0:0 p"}})
		if got := c.at(t, carryAside+"/var/lib/dpkg/status"); got != "f 644 0:0 "+z {
			t.Errorf("the earlier move's records are %q", got)
		}
		if got := c.at(t, carryAside+"/var/lib/dpkg/status.1"); !strings.Contains(got, "Package: p\n") || strings.Contains(got, "Package: z\n") {
			t.Errorf("this move's records are %q", got)
		}
		c.say(t, "/var/lib/dpkg/status: it's /var/lib/devvm/carried/var/lib/dpkg/status.1, as an earlier one was in its place")
	})
	t.Run("settings alone", func(t *testing.T) {
		t.Parallel()
		q := deb{Name: "q", Version: "1", Conf: map[string]string{"etc/q.conf": "q\n"}}
		files, entry := ofPackage(q)
		entry = strings.Replace(entry, "Status: install ok installed\n", "Status: deinstall ok config-files\n", 1)
		files["var/lib/dpkg/info/q.list"] = aFile("/etc/q.conf\n")
		delete(files, "var/lib/dpkg/info/q.md5sums")
		vm := movedVM(files.with(forest{"var/lib/dpkg/status": aFile(carryStack("1")["var/lib/dpkg/status"].body + entry)}))
		c := newCarrier(t, vm)
		c.whole(t)
		c.everyKind(t)
		c.versionsOf(t, map[string]string{"q": "config-files"})
		c.expect(t, map[string]expect{
			"etc/q.conf":               {kind: "place", place: "f 644 0:0 q\n"},
			"var/lib/dpkg/info/q.list": {kind: "again", place: "f 644 0:0 /etc/q.conf\n"},
		})
		if got := c.at(t, carryAside+"/var/lib/dpkg/status"); got != "" {
			t.Errorf("its records are aside: %q", got)
		}
	})
}

// What the user told dpkg by hand goes aside, named, and dpkg's own rules
// don't.
func TestCarryDpkgRules(t *testing.T) {
	t.Parallel()
	const (
		stacks   = "/usr/bin/y\n/usr/bin/y.distrib\ngit\n"
		theirs   = "/usr/bin/x\n/usr/bin/x.real\n:\n"
		override = "root root 4755 /usr/bin/git\n"
	)
	for name, tc := range map[string]struct {
		stack forest // the old and new stacks' own
		mine  forest
		file  string
		kind  string
		said  string
	}{
		"a statoverride of the user's": {nil, forest{"var/lib/dpkg/statoverride": aFile(override)}, "statoverride", "aside", "you gave dpkg rules of your own"},
		"a diversion of the user's":    {nil, forest{"var/lib/dpkg/diversions": aFile(theirs)}, "diversions", "aside", "you gave dpkg rules of your own"},
		"the stack's own diversions":   {forest{"var/lib/dpkg/diversions": aFile(stacks)}, forest{"var/lib/dpkg/diversions": aFile(stacks)}, "diversions", "again", ""},
		"the stack's own statoverride": {forest{"var/lib/dpkg/statoverride": aFile(override)}, forest{"var/lib/dpkg/statoverride": aFile(override)}, "statoverride", "again", ""},
		"a package's diversion":        {forest{"var/lib/dpkg/diversions": aFile(stacks)}, forest{"var/lib/dpkg/diversions": aFile(stacks + "/usr/bin/z\n/usr/bin/z.real\ntool\n")}, "diversions", "again", ""},
		"what isn't a file":            {nil, forest{"var/lib/dpkg/statoverride": aLink("/nowhere")}, "statoverride", "again", ""},
		"no rules":                     {nil, forest{"var/lib/dpkg/x": aFile("x")}, "statoverride", "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			vm := movedVM(tc.mine)
			vm.old, vm.stack = vm.old.with(tc.stack), vm.stack.with(tc.stack)
			c := carried(t, vm)
			c.everyKind(t)
			p := "var/lib/dpkg/" + tc.file
			place, aside := "", ""
			if n, ok := tc.stack[p]; ok {
				place = "f 644 0:0 " + n.body
			}
			if tc.kind == "aside" {
				aside = "f 644 0:0 " + tc.mine[p].body
			}
			c.expect(t, map[string]expect{p: {tc.kind, place, aside, tc.said}})
			// Its one line is rules', as the plan put it aside, not leftovers.
			lines := 0
			if tc.said != "" {
				lines = 1
			}
			if r := c.report(t); strings.Count(r, "/"+p+": ") != lines || tc.said == "" && r != carryRenumbered {
				t.Errorf("the report is\n%s", r)
			}
		})
	}
}

// While another program has dpkg, a run that stopped in its installs can't
// end them, and one that has none to install goes on, saying what it
// couldn't do.
func TestCarryDpkgLocked(t *testing.T) {
	t.Parallel()
	locked := func(t *testing.T, c *carrier) {
		t.Helper()
		c.env = append(c.env, "DEVVM_CARRY_WAIT=2")
		c.fake(t, "dpkg", `case $1 in
--print-architecture) echo amd64 ;;
*) echo "dpkg: error: dpkg frontend lock was locked by another process with pid 1726" >&2; exit 2 ;;
esac`)
	}
	t.Run("installs begun", func(t *testing.T) {
		t.Parallel()
		c := newCarrier(t, installedVM(nil, sl, libsl))
		waitOnce(t, c, 2)
		c.archive(t, sl, libsl)
		c.put(t, carryMove+"/carry/installing", "")
		locked(t, c)
		out, code := c.carry(t)
		if code != 1 || !strings.Contains(out, "another program is using dpkg, so the installs that a run that stopped had begun can't be ended yet") {
			t.Errorf("exit %d:\n%s", code, out)
		}
	})
	t.Run("none to install", func(t *testing.T) {
		t.Parallel()
		c := newCarrier(t, movedVM(forest{"opt/a": aFile("a")}))
		locked(t, c)
		c.whole(t)
		c.say(t, "another program is using dpkg, so it doesn't have the architectures that you added, and debconf and ucf don't have your answers")
	})
}

// Each kind of place that the plan gives something that the new system has
// too: a folder that the user made, the accounts, a mount point, and a
// package's folder that the user changed.
func TestCarryKindsOfPlaces(t *testing.T) {
	t.Parallel()
	k := deb{Name: "k", Version: "1", Files: map[string]string{"usr/bin/k": "k"}, Folders: []string{"var/lib/k", "var/lib/kx"}}
	vm := installedVM(forest{
		"srv/x": aDir().mode(0o750), "srv/x/f": aFile("f"), "var/lib/docker": aDir(), "var/lib/docker/x": aFile("x"),
		"etc/gshadow": aFile("me:!::\n").mode(0o640), "etc/subuid": aFile("me:100000:65536\n"), "etc/subgid": aFile("me:100000:65536\n"),
		"var/lib/k": aDir().mode(0o700), "var/lib/kx": aDir().attr("user.k", "v"),
	}, k)
	vm.made = vm.made.with(forest{"srv/x": aDir(), "etc/gshadow": aFile("me:!::\n").mode(0o640), "etc/subuid": aFile("me:100000:65536\n"), "etc/subgid": aFile("me:100000:65536\n")})
	c := newCarrier(t, vm)
	c.archive(t, k)
	c.whole(t)
	c.everyKind(t)
	c.versionsOf(t, map[string]string{"k": "1"})
	kinds := c.kinds(t)
	for p, want := range map[string]string{
		"srv/x": "place", "etc/passwd": "place", "etc/group": "place", "etc/shadow": "place", "etc/gshadow": "place", "etc/subuid": "place", "etc/subgid": "place",
		"home": "again", "var/lib/docker": "again", "var/lib/k": "place", "var/lib/kx": "place",
	} {
		if kinds[p] != want {
			t.Errorf("%s is %q, want %q", p, kinds[p], want)
		}
	}
	c.expect(t, map[string]expect{
		"srv/x":      {kind: "place", place: "d 750 0:0"},
		"var/lib/k":  {kind: "place", place: "d 700 0:0"},
		"var/lib/kx": {kind: "place", place: "d 755 0:0 user.k=v"},
	})
}

// A link of the user's that leads nowhere until its package comes goes in
// after the package, whose script before its unpack reads it.
func TestCarryLinkAfterItsPackage(t *testing.T) {
	t.Parallel()
	p := deb{Name: "p", Version: "1", Files: map[string]string{"usr/share/p/p.conf": "p"}, Script: map[string]string{"etc/p.conf": "read"}}
	c := newCarrier(t, installedVM(forest{"etc/p.conf": aLink("/usr/share/p/p.conf")}, p))
	c.archive(t, p)
	c.whole(t)
	c.everyKind(t)
	c.versionsOf(t, map[string]string{"p": "1"})
	c.expect(t, map[string]expect{"etc/p.conf": {kind: "place", place: "l 0:0 /usr/share/p/p.conf"}})
}

// Files whose names getfattr doesn't write as they are, more of them than
// one batch asks, have their attributes looked at all the same: one that the
// new stack has without them is aside with them, and one without any is the
// stack's.
func TestCarryOddNamesAttributes(t *testing.T) {
	t.Parallel()
	names := []string{
		"new\nline", "back\\slash", "it's", `"quoted"`, "tab\there", "per%cent", "do$llar", "star*", "what?", "semi;colon",
		"amp&", "pipe|", "less<", "brace{", "hash#", "bang!", "eq=", "paren(", "bracket[", "caret^",
	}
	if runtime.GOOS == "linux" {
		names = append(names, "bytes\xff\xfe")
	}
	mine, theirs, want := forest{}, forest{}, map[string]expect{}
	for i, n := range names {
		with, without := "opt/odd/with "+n, "opt/odd/without "+n
		theirs[with], theirs[without] = aFile("same"), aFile("same")
		mine[without] = aFile("same")
		want[without] = expect{kind: "place", place: "f 644 0:0 same"}
		if n == "bytes\xff\xfe" { // the fakes' marks are JSON, which has no such name
			continue
		}
		mine[with] = aFile("same").attr("user.n", strconv.Itoa(i))
		want[with] = expect{"aside", "f 644 0:0 same", "f 644 0:0 same user.n=" + strconv.Itoa(i), "the new stack has one of its own there"}
	}
	vm := movedVM(mine)
	vm.stack = vm.stack.with(theirs)
	c := carried(t, vm)
	c.everyKind(t)
	c.expect(t, want)
}

// A choice among alternatives that the user had made, of what a package that
// waited ships, is made once it comes, and one that the user changes between
// the runs stays as they left it.
func TestCarryWaitedAlternative(t *testing.T) {
	t.Parallel()
	const (
		stock = "/usr/bin/editor\n\n/usr/bin/nano\n40\n/usr/bin/vim.tiny\n10\n"
		w     = "/usr/bin/w-editor"
		pager = "/usr/bin/pager\n\n/usr/bin/less\n50\n/usr/bin/more\n10\n\n"
	)
	alts := "var/lib/dpkg/alternatives/"
	// What its install in the old system left, where the user chose its editor.
	had := deb{Name: "w", Version: "1", Files: map[string]string{"usr/bin/w-editor": "w", alts + "editor": "manual\n" + stock + w + "\n5\n\n"}}
	pagers := forest{
		"usr/bin/less": aFile("less").mode(0o755), "usr/bin/more": aFile("more").mode(0o755), "usr/bin/pager": aLink("/etc/alternatives/pager"),
		"etc/alternatives/pager": aLink("/usr/bin/less"), alts + "pager": aFile("auto\n" + pager),
	}
	for name, tc := range map[string]struct {
		state   string                         // what w's install leaves editor's group at
		between func(t *testing.T, c *carrier) // what the user does between the runs
		editor  string                         // where editor's link leads at the end
	}{
		"waited": {"auto", nil, w},
		"set back to auto": {"auto", func(t *testing.T, c *carrier) {
			t.Helper()
			c.put(t, alts+"pager", "auto\n"+pager)
			must(t, os.Remove(filepath.Join(c.root, "etc/alternatives/pager")))
			must(t, os.Symlink("/usr/bin/less", filepath.Join(c.root, "etc/alternatives/pager")))
		}, w},
		"chosen between the runs": {"manual", func(t *testing.T, c *carrier) {
			t.Helper()
			c.put(t, alts+"editor", "manual\n"+stock+"\n")
			must(t, os.Remove(filepath.Join(c.root, "etc/alternatives/editor")))
			must(t, os.Symlink("/usr/bin/vim.tiny", filepath.Join(c.root, "etc/alternatives/editor")))
		}, "/usr/bin/vim.tiny"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			vm := installedVM(forest{"etc/alternatives/editor": aLink(w), alts + "pager": aFile("manual\n" + pager), "etc/alternatives/pager": aLink("/usr/bin/more")}, had)
			vm.old, vm.stack = vm.old.with(pagers), vm.stack.with(pagers)
			c := newCarrier(t, vm)
			// It sets a choice as update-alternatives does, for the next run to read.
			c.fake(t, "update-alternatives", `[ "$1" = --set ] || exit 0
f="$R/var/lib/dpkg/alternatives/$2"
[ -f "$f" ] || exit 2
{ echo manual; /usr/bin/tail -n +2 "$f"; } > "$f.new"
/bin/mv "$f.new" "$f"
/bin/rm -f "$R/etc/alternatives/$2"
/bin/ln -s "$3" "$R/etc/alternatives/$2"`)
			waitOnce(t, c, 1)
			c.say(t, "alternative editor: "+w+" was a choice of it, and isn't now", "alternative editor: you chose "+w+", which the new system doesn't have")
			if got := c.at(t, "etc/alternatives/pager"); got != "l 0:0 /usr/bin/more" {
				t.Fatalf("the user's pager is %q", got)
			}
			if tc.between != nil {
				tc.between(t, c)
			}
			now := had
			now.Files = map[string]string{"usr/bin/w-editor": "w", alts + "editor": tc.state + "\n" + stock + w + "\n5\n\n"}
			c.archive(t, now)
			c.whole(t)
			c.versionsOf(t, map[string]string{"w": "1"})
			if got := c.at(t, "etc/alternatives/editor"); got != "l 0:0 "+tc.editor {
				t.Errorf("editor's link is %q, want it to lead to %s", got, tc.editor)
			}
			if r := c.report(t); strings.Contains(r, "alternative editor:") {
				t.Errorf("the report still names editor:\n%s", r)
			}
			if pager := c.read(t, alts+"pager"); tc.between != nil && name == "set back to auto" && !strings.HasPrefix(pager, "auto\n") {
				t.Errorf("pager, which the user set back to auto, is\n%s", pager)
			}
			if hasCall(c.calls(t), "update-alternatives --set editor") != (tc.editor == w) {
				t.Errorf("update-alternatives was called:\n%s", strings.Join(c.calls(t), "\n"))
			}
		})
	}
}

// A key that the user's source is checked with, which a package of theirs
// ships, is in place before the package, as apt needs it to read the source.
func TestCarrySourceSigners(t *testing.T) {
	t.Parallel()
	key := deb{Name: "mine-keyring", Version: "1", Files: map[string]string{"usr/share/keyrings/mine.gpg": "key"}}
	c := newCarrier(t, installedVM(forest{
		"etc/apt/sources.list.d/mine.sources": aFile("Types: deb\nURIs: http://mine\nSuites: stable\nComponents: main\nSigned-By: /usr/share/keyrings/mine.gpg\n"),
	}, key))
	c.archive(t, key)
	c.whole(t)
	c.everyKind(t)
	c.versionsOf(t, map[string]string{"mine-keyring": "1"})
	c.expect(t, map[string]expect{
		"usr/share/keyrings/mine.gpg":         {kind: "place", place: "f 644 0:0 key"},
		"etc/apt/sources.list.d/mine.sources": {kind: "place", place: c.at(t, "etc/apt/sources.list.d/mine.sources")},
	})
	c.quiet(t)
}

// A plan that a run cut short leaves nothing that the next run's plan goes
// by.
func TestCarryPlanAgain(t *testing.T) {
	t.Parallel()
	c := newCarrier(t, movedVM(forest{"etc/hosts": aFile("127.0.0.1 localhost\n10.0.0.1 db\n")}))
	c.put(t, carryMove+"/carry.running", "")
	c.put(t, carryMove+"/carry/unread", "")
	c.put(t, carryMove+"/carry/mixed/hosts", "10.9.9.9 stale\n")
	c.whole(t)
	c.everyKind(t)
	c.quiet(t)
	if got := c.read(t, "etc/hosts"); !strings.Contains(got, "10.0.0.1 db\n") || strings.Contains(got, "stale") {
		t.Errorf("/etc/hosts is\n%s", got)
	}
}

// A log of the user's that the new system has made since the plan, just as
// it was, is the one log.
func TestCarryLogTwins(t *testing.T) {
	t.Parallel()
	c := newCarrier(t, movedVM(forest{"var/log/app.log": aFile("same\n")}))
	afterPlan(t, c, `printf 'same\n' > "$R/var/log/app.log"`)
	c.whole(t)
	c.everyKind(t)
	c.expect(t, map[string]expect{"var/log/app.log": {kind: "place", place: "f 644 0:0 same\n"}})
	if got := c.at(t, "var/log/app.log.previous"); got != "" {
		t.Errorf("there's a copy beside it: %q", got)
	}
	c.quiet(t)
}

// What goes aside into a folder that an earlier carry made for single files
// joins what's there.
func TestCarryAsideIntoEarlierFolder(t *testing.T) {
	t.Parallel()
	x := deb{Name: "x", Version: "1", Files: map[string]string{"var/lib/x/a": "a", "var/lib/x/b": "b"}, Folders: []string{"var/lib/x"}}
	c := newCarrier(t, installedVM(nil, x))
	c.plant(t, carryAside, forest{"var": aDir().mode(0o700), "var/lib": aDir().mode(0o700), "var/lib/x": aDir().mode(0o700), "var/lib/x/old": aFile("old")})
	c.whole(t)
	c.everyKind(t)
	for p, want := range map[string]string{"var/lib/x/old": "f 644 0:0 old", "var/lib/x/a": "f 644 0:0 a", "var/lib/x/b": "f 644 0:0 b", "var/lib/x.1": ""} {
		if got := c.at(t, carryAside+"/"+p); got != want {
			t.Errorf("%s aside is %q, want %q", p, got, want)
		}
	}
	if r := c.report(t); strings.Contains(r, "as an earlier one was in its place") {
		t.Errorf("the report names another place:\n%s", r)
	}
}

// A file of settings of the user's package that the plan put in place before
// the package, as the package ships it, is the package's in a later run, also
// when its name has a backslash: only what the user changes since is theirs.
func TestCarryShippedAhead(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		path    string
		changed bool
	}{
		"as shipped":          {"etc/p.conf", false},
		"a backslash":         {`etc/p\tb.conf`, false},
		"changed by the user": {"etc/p.conf", true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := deb{Name: "p", Version: "1", Files: map[string]string{"usr/bin/p": "p"}, Conf: map[string]string{tc.path: "p\n"}}
			b := deb{Name: "b", Version: "1", Files: map[string]string{"usr/bin/b": "b"}, Writes: tc.path}
			unfetched := b
			unfetched.Unfetched = true
			c := newCarrier(t, installedVM(nil, p, b))
			c.archive(t, p, unfetched)
			if out, code := c.carry(t); code != 0 || !strings.Contains(out, "\ndevvm-carry waiting 1\n") {
				t.Fatalf("exit %d:\n%s", code, out)
			}
			if k := c.kinds(t)[tc.path]; k != "place" {
				t.Fatalf("%s is %q", tc.path, k)
			}
			if tc.changed {
				c.put(t, tc.path, "mine\n")
			}
			c.archive(t, p, b)
			c.whole(t)
			c.versionsOf(t, map[string]string{"p": "1", "b": "1"})
			aside, named := c.at(t, carryAside+"/"+tc.path), strings.Contains(c.report(t), "/"+tc.path+": ")
			if tc.changed != (aside == "f 644 0:0 mine\n") || tc.changed != named {
				t.Errorf("aside it's %q, and it's named: %t\n%s", aside, named, c.report(t))
			}
		})
	}
}

// In a later run, a package's file put over one of the user's that came
// before it puts that one aside, once, and a package that this run left as it
// was takes nothing of what the user has changed since.
func TestCarryLaterTrampled(t *testing.T) {
	t.Parallel()
	o := deb{Name: "o", Version: "1", Files: map[string]string{"usr/bin/o": "o"}}
	b := deb{Name: "b", Version: "1", Files: map[string]string{"usr/bin/b": "b"}}
	o2, b2 := at(o, "2"), at(b, "2")
	o2.Files = map[string]string{"usr/bin/o": "o 2", "opt/o/new": "o's"}
	b2.Files = map[string]string{"usr/bin/b": "b 2", "opt/b/f": "b's"}
	unfetched := b2
	unfetched.Unfetched = true
	c := newCarrier(t, installedVM(forest{"opt/o/new": aFile("o's"), "opt/b/f": aFile("mine")}, o, b))
	c.archive(t, o2, unfetched)
	if out, code := c.carry(t); code != 0 || !strings.Contains(out, "\ndevvm-carry waiting 1\n") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	c.versionsOf(t, map[string]string{"o": "2"})
	c.put(t, "opt/o/new", "mine since")
	c.archive(t, o2, b2)
	c.whole(t)
	c.everyKind(t)
	c.versionsOf(t, map[string]string{"o": "2", "b": "2"})
	for p, want := range map[string]string{"opt/o/new": "f 644 0:0 mine since", "opt/b/f": "f 644 0:0 b's", carryAside + "/opt/b/f": "f 644 0:0 mine", carryAside + "/opt/b/f.1": "", carryAside + "/opt/o/new": ""} {
		if got := c.at(t, p); got != want {
			t.Errorf("%s is %q, want %q", p, got, want)
		}
	}
	c.say(t, "/opt/b/f: a package has one of its own there now")
	if r := c.report(t); strings.Contains(r, "/opt/o/new") {
		t.Errorf("the report names what the user changed since:\n%s", r)
	}
}
