package assets

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// The packages that a user installed in these cases.
var ( //nolint:gochecknoglobals // tables that nothing changes
	sl    = deb{Name: "sl", Version: "3", Files: map[string]string{"usr/games/sl": "choo", "usr/share/sl/x": "x"}, Conf: map[string]string{"etc/sl.conf": "sl\n"}, Needs: []string{"libsl"}}
	libsl = deb{Name: "libsl", Version: "1", Files: map[string]string{"usr/lib/libsl.so": "lib"}}
)

func at(d deb, version string) deb { d.Version = version; return d }

const autoLibsl = "Package: libsl\nArchitecture: amd64\nAuto-Installed: 1\n\n"

// say checks that the report has each line that starts so, once.
func (c *carrier) say(t *testing.T, lines ...string) {
	t.Helper()
	r := c.report(t)
	for _, l := range lines {
		if strings.Count("\n"+r, "\n"+l) != 1 {
			t.Errorf("the report doesn't say %q once:\n%s", l, r)
		}
	}
}

// quiet checks that the report has nothing but the new number of app.
func (c *carrier) quiet(t *testing.T) {
	t.Helper()
	if r := c.report(t); r != carryRenumbered {
		t.Errorf("the report is\n%s", r)
	}
}

// versionsOf checks what dpkg has of each package.
func (c *carrier) versionsOf(t *testing.T, want map[string]string) {
	t.Helper()
	for id, v := range want {
		if got := carryHas(t, c, id); got != v {
			t.Errorf("dpkg has %s as %q, want %q\n%s", id, got, v, carryRan(t, c))
		}
	}
}

// A package that the user installed comes back with what it needs, and
// with the settings that the user changed or deleted as they were.
func TestCarryInstalls(t *testing.T) {
	t.Parallel()
	d := sl
	d.Conf = map[string]string{"etc/sl.conf": "sl\n", "etc/sl.d/a": "a\n", "etc/sl.d/b": "b\n"}
	now := at(d, "3.1") // with another default for one that the user never changed
	now.Conf = map[string]string{"etc/sl.conf": "sl 3.1\n", "etc/sl.d/a": "a\n", "etc/sl.d/b": "b 3.1\n"}
	vm := installedVM(forest{
		"etc/sl.conf": aFile("mine\n"), "var/lib/apt/extended_states": aFile(autoLibsl),
		"var/lib/sl": aDir().own("777:777").mode(0o750), "var/lib/sl/db": aFile("data").own("777:777"),
	}, d, libsl)
	delete(vm.changed, "etc/sl.d/a")
	c := newCarrier(t, vm)
	c.archive(t, now, d, libsl)
	c.whole(t)
	c.everyKind(t)
	c.versionsOf(t, map[string]string{"sl": "3.1", "libsl": "1"})
	c.expect(t, map[string]expect{
		"usr/games/sl":  {kind: "dpkg", place: "f 755 0:0 choo"},
		"etc/sl.conf":   {kind: "place", place: "f 644 0:0 mine\n"},
		"etc/sl.d/a":    {},
		"etc/sl.d/b":    {kind: "place", place: "f 644 0:0 b 3.1\n"},
		"var/lib/sl":    {kind: "place", place: "d 750 888:888"},
		"var/lib/sl/db": {kind: "place", place: "f 644 888:888 data"},
	})
	if got := c.read(t, "var/lib/apt/extended_states"); got != autoLibsl {
		t.Errorf("apt's marks are\n%s", got)
	}
	c.quiet(t)
}

// What the user did with the stack's own packages is done again: an
// upgrade, a hold at a version, and a removal that keeps the settings.
func TestCarryUpgradesAndHolds(t *testing.T) {
	t.Parallel()
	status := func(from, to string) string {
		return strings.Replace(carryStack("1")["var/lib/dpkg/status"].body, from, to, 1)
	}
	tool, git := deb{Name: "tool", Version: "6", Files: map[string]string{"usr/bin/tool": "tool 6"}, Conf: map[string]string{"etc/tool.conf": "tool\n"}},
		deb{Name: "git", Version: "1", Files: map[string]string{"usr/bin/git": "git 1"}, Conf: map[string]string{"etc/git.conf": "git 1\n"}}
	upgraded := movedVM(forest{
		"var/lib/dpkg/status": aFile(status("Version: 5", "Version: 6")), "usr/bin/tool": aFile("tool 6").mode(0o755), "var/lib/dpkg/info/tool:amd64.md5sums": aFile(md5Of("tool 6") + "  usr/bin/tool\n"),
		"var/lib/dpkg/info/tool:amd64.list": carryStack("1")["var/lib/dpkg/info/tool:amd64.list"], "usr/lib/python3/mod.py": carryStack("1")["usr/lib/python3/mod.py"],
	})
	held := movedVM(forest{"var/lib/dpkg/status": aFile(status("install ok", "hold ok"))})
	removed := movedVM(forest{
		"var/lib/dpkg/status": aFile(strings.Replace(status("Package: tool\nStatus: install ok installed", "Package: tool\nStatus: deinstall ok config-files"), "Version: 5", "Config-Version: 5", 1)),
		"usr/bin/tool":        aGap(), "var/lib/dpkg/info/tool:amd64.md5sums": aGap(), "var/lib/dpkg/info/tool:amd64.list": aFile("/etc/tool.conf\n"),
	})
	for name, tc := range map[string]struct {
		vm    carryVM
		debs  []deb
		id    string
		want  string
		says  string
		aside string
	}{
		"an upgrade":                     {upgraded, []deb{tool}, "tool", "6", "", ""},
		"a newer one":                    {upgraded, []deb{at(tool, "7")}, "tool", "7", "", ""},
		"an upgrade that's gone":         {upgraded, nil, "tool", "5", "package tool: you had 6, and it's 5 now: no source has it", "usr/bin/tool"},
		"held at an old one":             {held, []deb{git, at(git, "2")}, "git", "1 held", "", ""},
		"held at one that's gone":        {held, []deb{at(git, "2")}, "git", "2 held", "package git: you had 1, and it's 2 now: no source has the version that you had", ""},
		"removed, but not its settings":  {removed, nil, "tool", "config-files", "", ""},
		"an upgrade that needs too much": {upgraded, []deb{{Name: "tool", Version: "6", Needs: []string{"none"}}}, "tool", "5", "package tool: you had 6, and it's 5 now: apt can't: E: Unable to satisfy", "usr/bin/tool"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newCarrier(t, tc.vm)
			c.archive(t, tc.debs...)
			c.whole(t)
			c.everyKind(t)
			c.versionsOf(t, map[string]string{tc.id: tc.want})
			if tc.says == "" {
				c.quiet(t)
			} else {
				c.say(t, tc.says)
			}
			if tc.aside != "" && c.at(t, carryAside+"/"+tc.aside) == "" {
				t.Errorf("%s isn't aside", tc.aside)
			}
		})
	}
}

// An install that would take something from the new system isn't done, and
// one that can be is, whatever becomes of the others.
func TestCarryInstallsTakeNothing(t *testing.T) {
	t.Parallel()
	rival, old := deb{Name: "rival", Version: "1", Files: map[string]string{"usr/bin/rival": "r"}, Conflicts: []string{"git"}},
		deb{Name: "old", Version: "1", Files: map[string]string{"usr/bin/old": "o"}, Needs: []string{"none"}}
	c := newCarrier(t, installedVM(nil, sl, libsl, rival, old))
	c.archive(t, sl, libsl, rival, old)
	c.whole(t)
	c.everyKind(t)
	c.versionsOf(t, map[string]string{"sl": "3", "libsl": "1", "git": "2", "tool": "5", "rival": "", "old": ""})
	c.say(t, "package rival 1: it isn't installed: that would remove git. ", "package old 1: it isn't installed: apt can't: E: Unable to satisfy dependencies.")
	c.expect(t, map[string]expect{
		"usr/bin/rival": {kind: "aside", aside: "f 755 0:0 r"}, "usr/bin/old": {kind: "aside", aside: "f 755 0:0 o"},
	})
	if strings.Contains(carryRan(t, c), "--remove ") {
		t.Errorf("it let apt remove something:\n%s", carryRan(t, c))
	}
}

// A package whose scripts or files fail goes with what needs it, and dpkg
// is whole after it.
func TestCarryInstallsThatFail(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"configure", "unpack"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			lib, other := libsl, deb{Name: "other", Version: "1", Files: map[string]string{"usr/bin/other": "o"}}
			lib.Fails = how
			c := newCarrier(t, installedVM(nil, sl, lib, other))
			c.archive(t, sl, lib, other)
			c.whole(t)
			c.everyKind(t)
			c.versionsOf(t, map[string]string{"sl": "config-files", "libsl": "", "other": "1", "git": "2"})
			c.say(t, "package libsl 1: it isn't installed: dpkg can't install it: ", "package sl 3: it isn't installed: it needs libsl, which can't be installed. ")
			c.expect(t, map[string]expect{"usr/games/sl": {kind: "aside", aside: "f 755 0:0 choo"}, "usr/lib/libsl.so": {kind: "aside", aside: "f 644 0:0 lib"}, "etc/sl.conf": {kind: "place", place: "f 644 0:0 sl\n"}})
		})
	}
}

// What the user's own files and a package's both want is the package's,
// and the user's is aside.
func TestCarryInstallsOverFiles(t *testing.T) {
	t.Parallel()
	newer, script := at(sl, "4"), libsl
	newer.Files = map[string]string{"usr/games/sl": "choo 4", "opt/sl/extra": "the package's", "opt/sl/same": "same"}
	script.Deletes = "opt/sl/cache"
	c := newCarrier(t, installedVM(forest{"opt/sl/extra": aFile("mine"), "opt/sl/same": aFile("same"), "opt/sl/cache": aFile("cache"), "opt/sl/other": aFile("other")}, sl, libsl))
	c.archive(t, newer, script)
	c.whole(t)
	c.everyKind(t)
	c.expect(t, map[string]expect{
		"opt/sl/extra": {"aside", "f 644 0:0 the package's", "f 644 0:0 mine", "a package has one of its own there now"},
		"opt/sl/cache": {"aside", "", "f 644 0:0 cache", "a package's script has deleted it"},
		"opt/sl/same":  {kind: "place", place: "f 644 0:0 same"},
		"opt/sl/other": {kind: "place", place: "f 644 0:0 other"},
	})
}

// A folder of a package's that the user moved elsewhere, with a link in its
// place, stays so, whichever of the two folders is listed first, and what a
// package has in it goes where the link leads.
func TestCarryFoldersMoved(t *testing.T) {
	t.Parallel()
	d := sl
	d.Folders = []string{"var/lib/sl"}
	d.Files = map[string]string{"usr/games/sl": "choo", "var/lib/sl/index": "the package's"}
	for _, to := range []string{"srv/sl", "opt/z/sl", "data/sl"} {
		t.Run(to, func(t *testing.T) {
			t.Parallel()
			vm := installedVM(nil, d, libsl)
			delete(vm.changed, "var/lib/sl/index")
			vm.changed = vm.changed.with(forest{"var/lib/sl": aLink("../../" + to), to: aDir(), to + "/db": aFile("data"), to + "/index": aFile("mine")})
			// Another one's script fails, and dpkg takes sl away too before it comes again.
			bad := deb{Name: "bad", Version: "1", Files: map[string]string{"usr/bin/bad": "b"}, Fails: "hang"}
			files, entry := ofPackage(bad)
			vm.changed = vm.changed.with(files)
			vm.changed["var/lib/dpkg/status"] = aFile(vm.changed["var/lib/dpkg/status"].body + entry)
			c := newCarrier(t, vm)
			c.archive(t, bad, d, libsl)
			c.whole(t)
			c.everyKind(t)
			c.versionsOf(t, map[string]string{"sl": "3", "bad": ""})
			c.expect(t, map[string]expect{
				"var/lib/sl":  {kind: "place", place: "l 0:0 ../../" + to},
				to + "/db":    {kind: "place", place: "f 644 0:0 data"},
				to + "/index": {"aside", "f 644 0:0 the package's", "f 644 0:0 mine", "a package has one of its own there now"},
			})
		})
	}
}

// A package's folder that the user's link has in their home, or in a
// project, keeps what the user has there, and gets nothing of the package's.
func TestCarryLinksOutOfTheSystem(t *testing.T) {
	t.Parallel()
	for name, link := range map[string]forest{
		"at once":           {"var/lib/sl": aLink("../../home/me/site")},
		"by a link between": {"var/lib/sl": aLink("../../srv/sl"), "srv/sl": aLink("../home/me/site")},
		"in a moved folder": {"var/lib/sl": aLink("../../srv/sl"), "srv/sl": aDir(), "srv/sl/site": aLink("../../home/me/site")},
	} {
		for _, fails := range []string{"", "configure"} {
			t.Run(name+" "+fails, func(t *testing.T) {
				t.Parallel()
				at := "var/lib/sl/"
				if name == "in a moved folder" {
					at += "site/"
				}
				d, vm := siteVM(at, link)
				d.Fails, d.Unsummed = fails, name == "by a link between"
				// Another one's script fails, and dpkg takes that one away.
				bad := deb{Name: "bad", Version: "1", Files: map[string]string{at + "bad": "b"}, Fails: "configure"}
				files, entry := ofPackage(bad)
				delete(files, at+"bad")
				vm.changed = vm.changed.with(files)
				vm.changed["var/lib/dpkg/status"] = aFile(vm.changed["var/lib/dpkg/status"].body + entry)
				c := newCarrier(t, vm)
				c.archive(t, bad, d, libsl)
				c.whole(t)
				c.everyKind(t)
				homeIs(t, c, map[string]string{"index": "mine", "empty": "", "sub": "", "new": "missing"})
				if fails != "" {
					c.versionsOf(t, map[string]string{"sl": "config-files"})
				} else {
					c.versionsOf(t, map[string]string{"sl": "3"})
					c.say(t, "/"+strings.TrimSuffix(map[string]string{"at once": "var/lib/sl", "by a link between": "var/lib/sl", "in a moved folder": "srv/sl/site"}[name], "/")+": it leads to files of your own out of the system")
					if l := c.read(t, "var/lib/dpkg/info/sl.list"); !strings.Contains(l, at+"new\n") {
						t.Errorf("dpkg's list of a package that's whole is\n%s", l)
					}
				}
				for p, l := range link {
					if l.kind == 'l' && c.at(t, p) != "l 0:0 "+l.body {
						t.Errorf("%s is %q", p, c.at(t, p))
					}
				}
				if r := c.report(t); strings.Contains(r, "you deleted it") {
					t.Errorf("it names a file that nobody deleted:\n%s", r)
				}
			})
		}
	}
}

// siteVM is a VM whose user has a folder of sl's, at, in their home by link.
func siteVM(at string, link forest) (deb, carryVM) {
	d := sl
	d.Folders = []string{strings.TrimSuffix(at, "/"), at + "sub", at + "empty"}
	d.Files = map[string]string{"usr/games/sl": "choo", at + "index": "the package's", at + "new": "the package's", at + "sub/x": "the package's"}
	vm := installedVM(nil, d, libsl)
	for _, p := range []string{"index", "new", "sub/x", "sub", "empty", ""} {
		delete(vm.changed, strings.TrimSuffix(at+p, "/"))
	}
	vm.changed = vm.changed.with(link)
	mine := func(n node) node { return n.own("1000:1000") }
	vm.made = vm.made.with(forest{
		"home/me/site": mine(aDir()), "home/me/site/index": mine(aFile("mine")), "home/me/site/empty": mine(aDir()),
		"home/me/site/sub": mine(aDir()), "home/me/site/sub/x": mine(aFile("mine")),
	})
	return d, vm
}

// homeIs checks the folder that siteVM's link leads to: a file has its
// content, "" is a folder, and missing is nothing at all. All of it is the
// user's.
func homeIs(t *testing.T, c *carrier, want map[string]string) {
	t.Helper()
	for p, w := range want {
		full := map[string]string{"": "d 755 1000:1000", "missing": ""}
		got := c.at(t, "home/me/site/"+p)
		if f, ok := full[w]; ok && got != f || !ok && got != "f 644 1000:1000 "+w {
			t.Errorf("%s in the home is %q, want %q", p, got, w)
		}
	}
}

// What the user does in such a folder after a run that stopped, at any
// command, stays, when the next run goes on and when it gives up.
func TestCarryLinksOutStopped(t *testing.T) {
	t.Parallel()
	for _, fails := range []string{"", "configure"} {
		for _, closing := range []bool{false, true} {
			t.Run(fails+map[bool]string{false: "-goes-on", true: "-gives-up"}[closing], func(t *testing.T) {
				t.Parallel()
				d, vm := siteVM("var/lib/sl/", forest{"var/lib/sl": aLink("../../home/me/site")})
				d.Fails = fails
				c := newCarrier(t, vm)
				c.archive(t, d, libsl)
				stops, restore := c.stops(t, "")
				for _, s := range stops {
					restore(s)
					c.put(t, "home/me/site/index", "newer")
					c.put(t, "home/me/site/new", "new")
					if !closing {
						c.whole(t)
					} else if out, code := c.carry(t, "close"); code != 0 || !strings.HasSuffix(out, "\ndevvm-carry done\n") {
						t.Fatalf("stopped at %s, exit %d:\n%s", filepath.Base(s), code, out)
					}
					for p, want := range map[string]string{"index": "newer", "new": "new", "sub/x": "mine"} {
						if got := c.read(t, "home/me/site/"+p); got != want {
							t.Fatalf("stopped at %s, %s in the home is %q, want %q", filepath.Base(s), p, got, want)
						}
					}
				}
			})
		}
	}
}

// Such a link is named for a file that isn't as its package ships it, and
// not when the user has all of the package's files there.
func TestCarryLinksOutNamed(t *testing.T) {
	t.Parallel()
	for name, body := range map[string]string{"as shipped": "the package's", "the user's": "mine"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d, vm := siteVM("var/lib/sl/", forest{"var/lib/sl": aLink("../../home/me/site")})
			for p := range vm.made {
				if strings.HasPrefix(p, "home/me/site/") && vm.made[p].kind != 'd' {
					vm.made[p] = aFile("the package's").own("1000:1000")
				}
			}
			vm.made["home/me/site/new"], vm.made["home/me/site/sub/x"] = aFile("the package's").own("1000:1000"), aFile(body).own("1000:1000")
			c := newCarrier(t, vm)
			c.archive(t, d, libsl)
			c.whole(t)
			if name == "as shipped" {
				c.quiet(t)
			} else {
				c.say(t, "/var/lib/sl: it leads to files of your own out of the system")
			}
		})
	}
}

// An upgrade of the stack's own package deletes nothing of a folder that
// the user moved to their home while it waited, whatever its versions have.
func TestCarryUpgradeLinksOut(t *testing.T) {
	t.Parallel()
	status := strings.Replace(carryStack("1")["var/lib/dpkg/status"].body, "Version: 5", "Version: 6", 1)
	vm := movedVM(forest{
		"var/lib/dpkg/status": aFile(status), "usr/bin/tool": aFile("tool 6").mode(0o755), "var/lib/dpkg/info/tool:amd64.md5sums": aFile(md5Of("tool 6") + "  usr/bin/tool\n"),
		"var/lib/dpkg/info/tool:amd64.list": carryStack("1")["var/lib/dpkg/info/tool:amd64.list"], "usr/lib/python3/mod.py": aFile("mod"),
	})
	vm.made = vm.made.with(forest{"home/me/py": aDir().own("1000:1000"), "home/me/py/mod.py": aFile("mine").own("1000:1000")})
	c := newCarrier(t, vm)
	must(t, os.WriteFile(filepath.Join(c.dir, updateFile), []byte(offline), 0o600))
	if out, code := c.carry(t); code != 0 || !strings.Contains(out, "\ndevvm-carry waiting 1\n") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	py := filepath.Join(c.root, "usr/lib/python3")
	must(t, errors.Join(os.Remove(filepath.Join(c.dir, updateFile)), os.RemoveAll(py), os.Symlink("../../home/me/py", py)))
	c.archive(t, deb{Name: "tool", Version: "6", Files: map[string]string{"usr/bin/tool": "tool 6"}, Conf: map[string]string{"etc/tool.conf": "tool\n"}})
	c.whole(t)
	c.everyKind(t)
	c.versionsOf(t, map[string]string{"tool": "6"})
	if got := c.at(t, "home/me/py/mod.py"); got != "f 644 1000:1000 mine" {
		t.Errorf("the user's file is %q", got)
	}
}

// A folder that the user moved to their home while its package waited is
// theirs too, after one run that waits or two, and the link is named.
func TestCarryLinksOutSince(t *testing.T) {
	t.Parallel()
	for _, runs := range []int{1, 2} {
		t.Run(strconv.Itoa(runs), func(t *testing.T) {
			t.Parallel()
			c, d := linkedSince(t, runs)
			c.archive(t, d, libsl)
			c.whole(t)
			c.everyKind(t)
			c.versionsOf(t, map[string]string{"sl": "3"})
			homeIs(t, c, map[string]string{"index": "mine", "new": "missing", "sub/x": "mine"})
			c.say(t, "/var/lib/sl: it leads to files of your own out of the system")
			if r := c.report(t); strings.Contains(r, "/var/lib/sl/index:") || strings.Contains(r, "/var/lib/sl/sub/x:") {
				t.Errorf("it names the user's own files as the package's:\n%s", r)
			}
		})
	}
}

// linkedSince is a carry that has waited runs times, with the user's link to
// their home made after the first.
func linkedSince(t *testing.T, runs int) (*carrier, deb) {
	t.Helper()
	d, vm := siteVM("var/lib/sl/", forest{"opt/a": aFile("a")})
	c := newCarrier(t, vm)
	must(t, os.WriteFile(filepath.Join(c.dir, updateFile), []byte(offline), 0o600))
	waitsFor(t, c)
	folder := filepath.Join(c.root, "var/lib/sl")
	must(t, errors.Join(os.RemoveAll(folder), os.Symlink("../../home/me/site", folder)))
	for range runs - 1 {
		if out, code := c.carry(t); code != 0 || !strings.Contains(out, "\ndevvm-carry waiting 2\n") {
			t.Fatalf("exit %d:\n%s", code, out)
		}
	}
	must(t, os.Remove(filepath.Join(c.dir, updateFile)))
	return c, d
}

// A later run that stops at any command, after two that waited, leaves the
// user's folder as it was.
func TestCarryLinksOutSinceStopped(t *testing.T) {
	t.Parallel()
	c, d := linkedSince(t, 2)
	c.archive(t, d, libsl)
	stops, restore := c.stops(t, "")
	for _, s := range stops {
		restore(s)
		c.whole(t)
		for p, want := range map[string]string{"index": "mine", "sub/x": "mine", "new": ""} {
			if got := c.read(t, "home/me/site/"+p); got != want {
				t.Fatalf("stopped at %s, %s in the home is %q, want %q", filepath.Base(s), p, got, want)
			}
		}
	}
}

// Settings that the user wrote after the first run, over two that waited,
// go aside when a package's script changes them.
func TestCarrySettingsSince(t *testing.T) {
	t.Parallel()
	s := sl
	s.Writes = "etc/gen.conf"
	c := newCarrier(t, installedVM(forest{"opt/a": aFile("a")}, s, libsl))
	must(t, os.WriteFile(filepath.Join(c.dir, updateFile), []byte(offline), 0o600))
	waitsFor(t, c)
	c.put(t, "etc/gen.conf", "mine since")
	if out, code := c.carry(t); code != 0 || !strings.Contains(out, "\ndevvm-carry waiting 2\n") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	must(t, os.Remove(filepath.Join(c.dir, updateFile)))
	c.archive(t, s, libsl)
	c.whole(t)
	c.everyKind(t)
	if got := c.at(t, carryAside+"/etc/gen.conf"); !strings.HasSuffix(got, " mine since") {
		t.Errorf("the user's copy is %q", got)
	}
	c.say(t, "/etc/gen.conf: a package's script has changed or deleted it, so yours is in /var/lib/devvm/carried/etc/gen.conf")
}

// A link that a package ships to /dev/null, which masks a unit, is the
// package's: it goes with a package that fails, and comes with a newer one.
func TestCarryPackageMasks(t *testing.T) {
	t.Parallel()
	const unit = "usr/lib/systemd/system/bad.service"
	for name, archived := range map[string]string{"failing": "1", "newer": "2"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			bad := deb{Name: "bad", Version: "1", Files: map[string]string{"usr/bin/bad": "b"}, Links: map[string]string{unit: "/dev/null"}}
			c := newCarrier(t, installedVM(forest{"opt/a": aFile("a")}, bad))
			now := at(bad, archived)
			if name == "failing" {
				now.Fails = "configure"
			}
			c.archive(t, now)
			c.whole(t)
			c.everyKind(t)
			kind, place := c.kinds(t)[unit], c.at(t, unit)
			if name == "failing" {
				c.versionsOf(t, map[string]string{"bad": ""})
				if kind != "aside" || place != "" || c.at(t, carryAside+"/"+unit) != "l 0:0 /dev/null" || !strings.Contains(c.report(t), "package bad 1: ") {
					t.Errorf("the mask is %q, in its place %q, aside %q; the report:\n%s", kind, place, c.at(t, carryAside+"/"+unit), c.report(t))
				}
			} else if c.versionsOf(t, map[string]string{"bad": "2"}); kind != "dpkg" || place != "l 0:0 /dev/null" {
				t.Errorf("the mask is %q, in its place %q", kind, place)
			}
		})
	}
}

// A package that the user held at a version that's gone comes at the one
// that's offered, and the link to their home is named for what it lacks.
func TestCarryHeldLinksOut(t *testing.T) {
	t.Parallel()
	for _, held := range []bool{false, true} {
		t.Run(strconv.FormatBool(held), func(t *testing.T) {
			t.Parallel()
			d, vm := siteVM("var/lib/sl/", forest{"var/lib/sl": aLink("../../home/me/site")})
			if held {
				b := vm.changed["var/lib/dpkg/status"].body
				vm.changed["var/lib/dpkg/status"] = aFile(strings.Replace(b, "Package: sl\nStatus: install ok", "Package: sl\nStatus: hold ok", 1))
			}
			c := newCarrier(t, vm)
			c.archive(t, at(d, "4"), libsl)
			c.whole(t)
			c.everyKind(t)
			c.versionsOf(t, map[string]string{"sl": map[bool]string{false: "4", true: "4 held"}[held]})
			homeIs(t, c, map[string]string{"index": "mine", "new": "missing", "sub/x": "mine"})
			c.say(t, "/var/lib/sl: it leads to files of your own out of the system")
		})
	}
}

// A run killed while it gives back what a package found in /var/lib leaves
// no half of a file there for the next one to keep.
func TestCarryStateCut(t *testing.T) {
	t.Parallel()
	d := sl
	d.Fails = "state"
	d.Files = map[string]string{"usr/games/sl": "choo", "var/lib/sl/made": "the package's whole database"}
	vm := installedVM(forest{"var/lib/sl": aDir().mode(0o750), "var/lib/sl/old": aFile("old")}, d, libsl)
	delete(vm.changed, "var/lib/sl/made")
	if runtime.GOOS != "linux" {
		t.Skip("the fake finds the carry to kill in /proc")
	}
	c := newCarrier(t, vm)
	c.archive(t, d, libsl)
	cp := c.behind(t, "cp")
	// cp writes half of the file, then the carry is killed.
	c.fake(t, "cp", `case "$*" in *state/new*) printf 'the pack' > "$3"; echo x > "$T/killed"; p=$$
  for i in 1 2 3 4 5 6; do p=$(/usr/bin/ps -o ppid= -p $p | /usr/bin/tr -d ' '); /usr/bin/tr '\0' ' ' < /proc/$p/cmdline | /usr/bin/grep -q 'user=me' && kill -9 $p; done; exit 1 ;; esac
exec `+cp+` "$@"`)
	out, code := c.carry(t)
	if _, err := os.Stat(filepath.Join(c.dir, "killed")); err != nil {
		t.Fatalf("not killed, exit %d:\n%s", code, out)
	}
	must(t, os.Rename(strings.Trim(cp, "'"), filepath.Join(c.bin, "cp")))
	c.whole(t)
	c.everyKind(t)
	if got := c.read(t, "var/lib/sl/made"); got != "the package's whole database" {
		t.Errorf("made is %q", got)
	}
	if got := c.at(t, "var/lib/sl"); !strings.HasPrefix(got, "d 750 ") {
		t.Errorf("the folder is %q", got)
	}
}

// A file of settings that the user has elsewhere, with a link in its place,
// stays theirs, and so does the link.
func TestCarrySettingsElsewhere(t *testing.T) {
	t.Parallel()
	vm := installedVM(forest{"etc/sl.conf": aLink("../home/me/sl.conf")}, sl, libsl)
	vm.made = vm.made.with(forest{"home/me/sl.conf": aFile("sl\n").own("1000:1000")})
	d := at(sl, "4")
	d.Conf = map[string]string{"etc/sl.conf": "sl 4\n"}
	c := newCarrier(t, vm)
	c.archive(t, d, libsl)
	c.whole(t)
	c.everyKind(t)
	c.versionsOf(t, map[string]string{"sl": "4"})
	c.expect(t, map[string]expect{"etc/sl.conf": {kind: "place", place: "l 0:0 ../home/me/sl.conf"}})
	if got := c.at(t, "home/me/sl.conf"); got != "f 644 1000:1000 sl\n" {
		t.Errorf("the user's settings are %q", got)
	}
	// dpkg keeps what it knew of the file, so the user's next upgrade sees it as theirs.
	if s := c.read(t, "var/lib/dpkg/status"); !strings.Contains(s, " /etc/sl.conf "+md5Of("sl\n")+"\n") {
		t.Errorf("dpkg's status is\n%s", s)
	}
}

// A unit of a package's that the user masked with a link to /dev/null stays
// masked.
func TestCarryUsersMask(t *testing.T) {
	t.Parallel()
	const unit = "usr/lib/systemd/system/sl.service"
	d := sl
	d.Files = map[string]string{"usr/games/sl": "choo", unit: "[Service]\n"}
	c := newCarrier(t, installedVM(forest{unit: aLink("/dev/null")}, d, libsl))
	c.archive(t, d, libsl)
	c.whole(t)
	c.everyKind(t)
	c.versionsOf(t, map[string]string{"sl": "3"})
	c.expect(t, map[string]expect{unit: {kind: "place", place: "l 0:0 /dev/null"}})
}

// What a later run's packages did is theirs: a third run doesn't take it for
// the user's.
func TestCarryLaterRunsOwnWrites(t *testing.T) {
	t.Parallel()
	a := deb{Name: "a", Version: "1", Files: map[string]string{"usr/bin/a": "a"}, Writes: "etc/x"}
	b := deb{Name: "b", Version: "1", Files: map[string]string{"usr/bin/b": "b"}, Writes: "etc/x"}
	c := newCarrier(t, installedVM(forest{"opt/o": aFile("o")}, a, b))
	must(t, os.WriteFile(filepath.Join(c.dir, updateFile), []byte(offline), 0o600))
	if out, code := c.carry(t); code != 0 || !strings.Contains(out, "\ndevvm-carry waiting 2\n") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	must(t, os.Remove(filepath.Join(c.dir, updateFile)))
	unfetched := b
	unfetched.Unfetched = true
	c.archive(t, a, unfetched)
	if out, code := c.carry(t); code != 0 || !strings.Contains(out, "\ndevvm-carry waiting 1\n") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	if got := c.read(t, "etc/x"); got != "a" {
		t.Fatalf("a's script wrote %q", got)
	}
	// What only the installs needed is gone with them, the scripts' mark with the run.
	for _, p := range []string{"carry/etc", "carry/since", "carry/etc.list", "carry/was", "carry/scripts", "carry.running"} {
		if c.what(p) {
			t.Errorf("%s is there after the run", p)
		}
	}
	c.archive(t, a, b)
	c.whole(t)
	c.everyKind(t)
	c.versionsOf(t, map[string]string{"a": "1", "b": "1"})
	if got := c.at(t, carryAside+"/etc/x"); got != "" {
		t.Errorf("a's own file is aside as %q", got)
	}
	if r := c.report(t); strings.Contains(r, "/etc/x") {
		t.Errorf("the report names a's own file:\n%s", r)
	}
}

// The user's file that a package's script changed in one run, and another's
// in the next, is aside once, as the user had it.
func TestCarryUsersFileOverTwoRuns(t *testing.T) {
	t.Parallel()
	a := deb{Name: "a", Version: "1", Files: map[string]string{"usr/bin/a": "a"}, Writes: "etc/x"}
	b := deb{Name: "b", Version: "1", Files: map[string]string{"usr/bin/b": "b"}, Writes: "etc/x"}
	c := newCarrier(t, installedVM(forest{"opt/o": aFile("o")}, a, b))
	must(t, os.WriteFile(filepath.Join(c.dir, updateFile), []byte(offline), 0o600))
	if out, code := c.carry(t); code != 0 || !strings.Contains(out, "\ndevvm-carry waiting 2\n") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	c.put(t, "etc/x", "mine")
	must(t, os.Remove(filepath.Join(c.dir, updateFile)))
	unfetched := b
	unfetched.Unfetched = true
	c.archive(t, a, unfetched)
	if out, code := c.carry(t); code != 0 || !strings.Contains(out, "\ndevvm-carry waiting 1\n") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	c.archive(t, a, b)
	c.whole(t)
	c.everyKind(t)
	if got := c.at(t, carryAside+"/etc/x"); !strings.HasSuffix(got, " mine") {
		t.Errorf("the user's copy is %q", got)
	}
	if got, r := c.at(t, carryAside+"/etc/x.1"), c.report(t); got != "" || strings.Contains(r, "/etc/x.1") {
		t.Errorf("a's own file is aside too, as %q:\n%s", got, r)
	}
}

// laterRuns is a carry whose first run left a and b waiting, the user's
// /etc/x made since with mine, and b's download failing.
func laterRuns(t *testing.T, a, b deb, mine string) *carrier {
	t.Helper()
	c := newCarrier(t, installedVM(forest{"opt/o": aFile("o")}, a, b))
	must(t, os.WriteFile(filepath.Join(c.dir, updateFile), []byte(offline), 0o600))
	if out, code := c.carry(t); code != 0 || !strings.Contains(out, "\ndevvm-carry waiting 2\n") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	if mine != "" {
		c.put(t, "etc/x", mine)
	}
	must(t, os.Remove(filepath.Join(c.dir, updateFile)))
	unfetched := b
	unfetched.Unfetched = true
	c.archive(t, a, unfetched)
	return c
}

// An edit that the user makes to their /etc/x while a later run is stopped
// is aside once a script changes the file in the run after.
func TestCarryEditWhileStopped(t *testing.T) {
	t.Parallel()
	a := deb{Name: "a", Version: "1", Files: map[string]string{"usr/bin/a": "a"}}
	b := deb{Name: "b", Version: "1", Files: map[string]string{"usr/bin/b": "b"}, Writes: "etc/x"}
	c := laterRuns(t, a, b, "v1")
	unfetched := b
	unfetched.Unfetched = true
	stops, restore := c.stops(t, "")
	st := filepath.Join(c.root, carryMove, "carry")
	there := func(p string) bool { _, err := os.Lstat(p); return err == nil }
	tried := 0
	for _, s := range stops {
		restore(s)
		if !there(filepath.Join(st, "later")) || !there(filepath.Join(st, "etc")) || there(filepath.Join(st, "did.installs")) || there(filepath.Join(c.root, carryMove, "carry.done")) {
			continue
		}
		tried++
		c.put(t, "etc/x", "v2")
		c.archive(t, a, unfetched)
		if out, code := c.carry(t); code != 0 || !strings.Contains(out, "\ndevvm-carry waiting 1\n") {
			t.Fatalf("stopped at %s, exit %d:\n%s", filepath.Base(s), code, out)
		}
		c.archive(t, a, b)
		c.whole(t)
		found := false
		for _, n := range []string{"", ".1", ".2", ".3"} {
			found = found || strings.HasSuffix(c.at(t, carryAside+"/etc/x"+n), " v2")
		}
		if !found {
			t.Fatalf("stopped at %s, the user's v2 is gone: /etc/x is %q\n%s", filepath.Base(s), c.read(t, "etc/x"), c.report(t))
		}
	}
	if tried == 0 {
		t.Fatal("no stop with /etc copied and the installs to come")
	}
}

// A package's own /etc/x, which took the place of the user's in a later run
// that stopped after its installs, is the package's in the run after.
func TestCarryKeptThenAStopAfterInstalls(t *testing.T) {
	t.Parallel()
	a := deb{Name: "a", Version: "1", Files: map[string]string{"usr/bin/a": "a"}, Writes: "etc/x"}
	b := deb{Name: "b", Version: "1", Files: map[string]string{"usr/bin/b": "b"}, Writes: "etc/x"}
	c := laterRuns(t, a, b, "mine")
	unfetched := b
	unfetched.Unfetched = true
	stops, restore := c.stops(t, "")
	st := filepath.Join(c.root, carryMove, "carry")
	there := func(p string) bool { _, err := os.Lstat(p); return err == nil }
	tried := 0
	for _, s := range stops {
		restore(s)
		if !there(filepath.Join(st, "did.installs")) || there(filepath.Join(c.root, carryMove, "carry.done")) {
			continue
		}
		tried++
		c.archive(t, a, unfetched)
		if out, code := c.carry(t); code != 0 || !strings.Contains(out, "\ndevvm-carry waiting 1\n") {
			t.Fatalf("stopped at %s, exit %d:\n%s", filepath.Base(s), code, out)
		}
		c.archive(t, a, b)
		c.whole(t)
		if got := c.at(t, carryAside+"/etc/x"); !strings.HasSuffix(got, " mine") {
			t.Errorf("stopped at %s, the user's copy is %q", filepath.Base(s), got)
		}
		if got, r := c.at(t, carryAside+"/etc/x.1"), c.report(t); got != "" || strings.Contains(r, "/etc/x.1") {
			t.Fatalf("stopped at %s, a's own file is aside too, as %q:\n%s", filepath.Base(s), got, r)
		}
	}
	if tried == 0 {
		t.Fatal("no stop after the installs")
	}
}

// Without a whole record of what /etc held when the last run ended, a file
// that a script changes may be the user's, so it goes aside and is named so.
func TestCarryWithoutARecord(t *testing.T) {
	t.Parallel()
	for name, spoil := range map[string]func(string) error{
		"whole":   func(string) error { return nil },
		"missing": os.Remove,
		"cut short": func(f string) error {
			b, err := os.ReadFile(f) //nolint:gosec // G304: the harness's own file
			i := strings.LastIndex(strings.TrimSuffix(string(b), "\n"), "\n")
			return errors.Join(err, os.WriteFile(f, b[:i+1], 0o600))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := deb{Name: "a", Version: "1", Files: map[string]string{"usr/bin/a": "a"}, Writes: "etc/x"}
			b := deb{Name: "b", Version: "1", Files: map[string]string{"usr/bin/b": "b"}}
			c := newCarrier(t, installedVM(forest{"opt/o": aFile("o")}, a, b))
			c.put(t, "etc/x", "the stack's")
			c.put(t, carryLowers+"/etc/x", "the stack's")
			must(t, os.WriteFile(filepath.Join(c.dir, updateFile), []byte(offline), 0o600))
			if out, code := c.carry(t); code != 0 || !strings.Contains(out, "\ndevvm-carry waiting 2\n") {
				t.Fatalf("exit %d:\n%s", code, out)
			}
			must(t, errors.Join(os.Remove(filepath.Join(c.dir, updateFile)), spoil(filepath.Join(c.root, carryMove, "carry/etc.rec"))))
			c.archive(t, a, b)
			c.whole(t)
			c.everyKind(t)
			aside := c.at(t, carryAside+"/etc/x")
			switch {
			case name == "whole":
				if aside != "" || strings.Contains(c.report(t), "/etc/x") {
					t.Errorf("the stack's file is aside as %q:\n%s", aside, c.report(t))
				}
			case !strings.HasSuffix(aside, " the stack's"):
				t.Errorf("the file is aside as %q", aside)
			default:
				c.say(t, "/etc/x: a package's script has changed or deleted it, and it may be yours, so yours is in /var/lib/devvm/carried/etc/x")
			}
		})
	}
}

// asideAs says whether the user's want is aside at /etc/name, or at a
// numbered name beside it.
func asideAs(t *testing.T, c *carrier, name, want string) bool {
	t.Helper()
	for _, n := range []string{"", ".1", ".2", ".3", ".4"} {
		if strings.HasSuffix(c.at(t, carryAside+"/etc/"+name+n), " "+want) {
			return true
		}
	}
	return false
}

// stopsWhere runs the carry's stops that pass, does what between the stop
// and the run that goes on, and checks after it. It fails without one.
func (c *carrier) stopsWhere(t *testing.T, pass func() bool, between, after func(stop string)) {
	t.Helper()
	stops, restore := c.stops(t, "")
	tried := 0
	for _, s := range stops {
		restore(s)
		if !pass() {
			continue
		}
		tried++
		between(filepath.Base(s))
		after(filepath.Base(s))
	}
	if tried == 0 {
		t.Fatal("no stop where the case is")
	}
}

// what says whether a file of the carry's own is there.
func (c *carrier) what(p string) bool {
	_, err := os.Lstat(filepath.Join(c.root, carryMove, p))
	return err == nil
}

// An edit that the user makes while a run is stopped after its installs, in
// the first run or a later one, is aside when a script changes the file in
// the run after.
func TestCarryEditAfterTheInstallsStop(t *testing.T) {
	t.Parallel()
	for _, first := range []bool{true, false} {
		t.Run(map[bool]string{true: "first", false: "later"}[first], func(t *testing.T) {
			t.Parallel()
			a := deb{Name: "a", Version: "1", Files: map[string]string{"usr/bin/a": "a"}, Writes: "etc/x"}
			b := deb{Name: "b", Version: "1", Files: map[string]string{"usr/bin/b": "b"}, Writes: "etc/x"}
			unfetched := b
			unfetched.Unfetched = true
			var c *carrier
			if first {
				a.Writes = ""
				c = newCarrier(t, installedVM(forest{"opt/o": aFile("o")}, a, b))
				must(t, os.WriteFile(filepath.Join(c.dir, updateFile), []byte(offline), 0o600))
			} else {
				c = laterRuns(t, a, b, "")
			}
			c.stopsWhere(t, func() bool { return c.what("carry/did.installs") && !c.what("carry.done") }, func(s string) {
				c.put(t, "etc/x", "mine")
				if first {
					must(t, os.WriteFile(filepath.Join(c.dir, updateFile), []byte(offline), 0o600))
				} else {
					c.archive(t, a, unfetched)
				}
				if out, code := c.carry(t); code != 0 || !strings.HasSuffix(out, "\ndevvm-carry done\n") {
					t.Fatalf("stopped at %s, exit %d:\n%s", s, code, out)
				}
				_ = os.Remove(filepath.Join(c.dir, updateFile))
				c.archive(t, a, b)
			}, func(s string) {
				c.whole(t)
				if !asideAs(t, c, "x", "mine") {
					t.Fatalf("stopped at %s, the user's edit is gone: /etc/x is %q\n%s", s, c.read(t, "etc/x"), c.report(t))
				}
			})
		})
	}
}

// A file that the user makes while the first run is stopped before a
// package's script writes it is aside.
func TestCarryEditBeforeTheScripts(t *testing.T) {
	t.Parallel()
	a := deb{Name: "a", Version: "1", Files: map[string]string{"usr/bin/a": "a"}, Writes: "etc/y"}
	b := deb{Name: "b", Version: "1", Files: map[string]string{"usr/bin/b": "b"}, Unfetched: true}
	c := newCarrier(t, installedVM(forest{"opt/o": aFile("o")}, a, b))
	c.archive(t, a, b)
	c.stopsWhere(t, func() bool { return !c.what("carry/did.installs") && !c.what("carry.done") && c.read(t, "etc/y") == "" }, func(s string) {
		c.put(t, "etc/y", "mine")
		c.archive(t, a, b)
		if out, code := c.carry(t); code != 0 || !strings.Contains(out, "\ndevvm-carry waiting 1\n") {
			t.Fatalf("stopped at %s, exit %d:\n%s", s, code, out)
		}
	}, func(s string) {
		if c.read(t, "etc/y") != "mine" && !asideAs(t, c, "y", "mine") {
			t.Fatalf("stopped at %s, the user's y is gone: /etc/y is %q\n%s", s, c.read(t, "etc/y"), c.report(t))
		}
	})
}

// What a later run that stopped wrote itself may be the user's when it goes
// on, and the report never says it's theirs for sure.
func TestCarryStoppedRunsOwnWrites(t *testing.T) {
	t.Parallel()
	a := deb{Name: "a", Version: "1", Files: map[string]string{"usr/bin/a": "a"}, Writes: "etc/x"}
	b := deb{Name: "b", Version: "1", Files: map[string]string{"usr/bin/b": "b"}, Writes: "etc/x"}
	unfetched := b
	unfetched.Unfetched = true
	c := laterRuns(t, a, b, "")
	c.stopsWhere(t, func() bool { return c.what("carry/later") && !c.what("carry.done") && c.read(t, "etc/x") == "a" }, func(s string) {
		c.archive(t, a, unfetched)
		if out, code := c.carry(t); code != 0 || !strings.Contains(out, "\ndevvm-carry waiting 1\n") {
			t.Fatalf("stopped at %s, exit %d:\n%s", s, code, out)
		}
		c.archive(t, a, b)
	}, func(s string) {
		c.whole(t)
		if r := c.report(t); strings.Contains(r, "/etc/x: a package's script has changed or deleted it, so") {
			t.Fatalf("stopped at %s, a's own /etc/x is named as the user's for sure:\n%s", s, r)
		}
	})
}

// A file of the user's that a later run's script changed before the run
// stopped may be theirs after it, never theirs for sure.
func TestCarryStoppedOverTheUsers(t *testing.T) {
	t.Parallel()
	a := deb{Name: "a", Version: "1", Files: map[string]string{"usr/bin/a": "a"}, Writes: "etc/x"}
	b := deb{Name: "b", Version: "1", Files: map[string]string{"usr/bin/b": "b"}, Writes: "etc/x"}
	unfetched := b
	unfetched.Unfetched = true
	c := laterRuns(t, a, b, "v1")
	c.stopsWhere(t, func() bool {
		return c.what("carry/later") && c.what("carry/etc") && !c.what("carry/did.installs") && !c.what("carry.done") && c.read(t, "etc/x") == "a"
	}, func(s string) {
		c.archive(t, a, unfetched)
		if out, code := c.carry(t); code != 0 || !strings.Contains(out, "\ndevvm-carry waiting 1\n") {
			t.Fatalf("stopped at %s, exit %d:\n%s", s, code, out)
		}
	}, func(s string) {
		if c.read(t, "etc/x") == "a" && strings.Contains(c.read(t, carryMove+"/carry/etc.rec"), "\tmine\t./etc/x\n") {
			t.Fatalf("stopped at %s, a's own /etc/x is the user's for sure:\n%s", s, c.read(t, carryMove+"/carry/etc.rec"))
		}
		if !asideAs(t, c, "x", "v1") {
			t.Fatalf("stopped at %s, the user's v1 is gone\n%s", s, c.report(t))
		}
		// v1 is named once, as the user's for sure.
		var named []string
		for l := range strings.Lines(c.report(t)) {
			if strings.HasPrefix(l, "/etc/x: ") && strings.HasSuffix(l, "carried/etc/x\n") {
				named = append(named, l)
			}
		}
		if len(named) != 1 || strings.Contains(named[0], "may be yours") {
			t.Fatalf("stopped at %s, the report names v1 so: %q", s, named)
		}
	})
}

// What the plan meant to put in place, where the new system has made its own
// since, is aside, and the system's file isn't the user's.
func TestCarryLateIsNotTheUsers(t *testing.T) {
	t.Parallel()
	a := deb{Name: "a", Version: "1", Files: map[string]string{"usr/bin/a": "a"}, Writes: "etc/plain"}
	b := deb{Name: "b", Version: "1", Files: map[string]string{"usr/bin/b": "b"}}
	c := newCarrier(t, installedVM(forest{"opt/o": aFile("o"), "etc/plain": aFile("mine")}, a, b))
	tar := c.behind(t, "tar")
	c.fake(t, "tar", `if [ "$1" = -x ] && [ ! -e "$T/made" ]; then echo new > "$R/etc/plain"; : > "$T/made"; fi
exec `+tar+` "$@"`)
	must(t, os.WriteFile(filepath.Join(c.dir, updateFile), []byte(offline), 0o600))
	if out, code := c.carry(t); code != 0 || !strings.Contains(out, "\ndevvm-carry waiting 2\n") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	if rec := c.read(t, carryMove+"/carry/etc.rec"); strings.Contains(rec, "\tmine\t./etc/plain\n") {
		t.Errorf("the system's /etc/plain is the user's in the record:\n%s", rec)
	}
	must(t, os.Remove(filepath.Join(c.dir, updateFile)))
	c.archive(t, a, b)
	c.whole(t)
	if !asideAs(t, c, "plain", "mine") {
		t.Errorf("the user's plain isn't aside:\n%s", c.report(t))
	}
	if got := c.at(t, carryAside+"/etc/plain.1"); got != "" {
		t.Errorf("the system's plain is aside too, as %q:\n%s", got, c.report(t))
	}
}

// The system's own file where the plan meant to put the user's isn't the
// user's either after a stop before the scripts.
func TestCarryLateIsNotTheUsersAfterAStop(t *testing.T) {
	t.Parallel()
	a := deb{Name: "a", Version: "1", Files: map[string]string{"usr/bin/a": "a"}}
	b := deb{Name: "b", Version: "1", Files: map[string]string{"usr/bin/b": "b"}, Writes: "etc/plain"}
	unfetched := b
	unfetched.Unfetched = true
	c := newCarrier(t, installedVM(forest{"opt/o": aFile("o"), "etc/plain": aFile("mine")}, a, b))
	tar := c.behind(t, "tar")
	c.fake(t, "tar", `if [ "$1" = -x ] && [ ! -e "$T/made" ]; then echo new > "$R/etc/plain"; : > "$T/made"; fi
exec `+tar+` "$@"`)
	c.archive(t, a, unfetched)
	c.stopsWhere(t, func() bool {
		return c.read(t, "etc/plain") == "new\n" && !c.what("carry/scripts") && !c.what("carry/did.installs") && !c.what("carry.done")
	}, func(s string) {
		c.archive(t, a, unfetched)
		if out, code := c.carry(t); code != 0 || !strings.Contains(out, "\ndevvm-carry waiting 1\n") {
			t.Fatalf("stopped at %s, exit %d:\n%s", s, code, out)
		}
		c.archive(t, a, b)
	}, func(s string) {
		if rec := c.read(t, carryMove+"/carry/etc.rec"); strings.Contains(rec, "\tmine\t./etc/plain\n") {
			t.Fatalf("stopped at %s, the system's /etc/plain is the user's:\n%s", s, rec)
		}
		c.whole(t)
		// The system's write can't be told from the user's, so it may be aside, but only as one that may be theirs.
		if got, r := c.at(t, carryAside+"/etc/plain.1"), c.report(t); got != "" && !strings.Contains(r, "/etc/plain: a package's script has changed or deleted it, and it may be yours, so") {
			t.Fatalf("stopped at %s, the system's plain is aside as %q, and not as one that may be the user's:\n%s", s, got, r)
		}
	})
}

// A file that the user makes while the first run is stopped before its first
// record is aside when a package's script writes it.
func TestCarryEditBeforeTheFirstRecord(t *testing.T) {
	t.Parallel()
	a := deb{Name: "a", Version: "1", Files: map[string]string{"usr/bin/a": "a"}, Writes: "etc/y"}
	b := deb{Name: "b", Version: "1", Files: map[string]string{"usr/bin/b": "b"}, Unfetched: true}
	c := newCarrier(t, installedVM(forest{"opt/o": aFile("o")}, a, b))
	c.archive(t, a, b)
	c.stopsWhere(t, func() bool { return c.what("carry.running") && !c.what("carry/etc.rec") }, func(s string) {
		c.put(t, "etc/y", "mine")
		c.archive(t, a, b)
		if out, code := c.carry(t); code != 0 || !strings.Contains(out, "\ndevvm-carry waiting 1\n") {
			t.Fatalf("stopped at %s, exit %d:\n%s", s, code, out)
		}
	}, func(s string) {
		if c.read(t, "etc/y") != "mine" && !asideAs(t, c, "y", "mine") {
			t.Fatalf("stopped at %s, the user's y is gone: /etc/y is %q\n%s", s, c.read(t, "etc/y"), c.report(t))
		}
	})
}

// A file that the user makes while the first run is stopped in its plan is
// aside when a package's script writes it.
func TestCarryEditDuringThePlan(t *testing.T) {
	t.Parallel()
	a := deb{Name: "a", Version: "1", Files: map[string]string{"usr/bin/a": "a"}, Writes: "etc/y"}
	b := deb{Name: "b", Version: "1", Files: map[string]string{"usr/bin/b": "b"}, Unfetched: true}
	c := newCarrier(t, installedVM(forest{"opt/o": aFile("o")}, a, b))
	c.archive(t, a, b)
	must(t, os.WriteFile(filepath.Join(c.dir, stopsInThePlan), nil, 0o600))
	c.stopsWhere(t, func() bool { return c.what("carry.running") && !c.what("carry/planned") }, func(s string) {
		c.put(t, "etc/y", "mine")
		c.archive(t, a, b)
		if out, code := c.carry(t); code != 0 || !strings.Contains(out, "\ndevvm-carry waiting 1\n") {
			t.Fatalf("stopped at %s, exit %d:\n%s", s, code, out)
		}
	}, func(s string) {
		if c.read(t, "etc/y") != "mine" && !asideAs(t, c, "y", "mine") {
			t.Fatalf("stopped at %s, the user's y is gone: /etc/y is %q\n%s", s, c.read(t, "etc/y"), c.report(t))
		}
	})
}

// An edit that the user makes to a file that the first run's plan put in
// place, while the run is stopped before its scripts, is theirs, when a
// script writes the file in that run or in the next.
func TestCarryEditOfThePlannedWhileStopped(t *testing.T) {
	t.Parallel()
	for _, now := range []bool{true, false} {
		t.Run(map[bool]string{true: "now", false: "next"}[now], func(t *testing.T) {
			t.Parallel()
			a := deb{Name: "a", Version: "1", Files: map[string]string{"usr/bin/a": "a"}}
			b := deb{Name: "b", Version: "1", Files: map[string]string{"usr/bin/b": "b"}}
			if now {
				a.Writes = "etc/x"
			} else {
				b.Writes = "etc/x"
			}
			unfetched := b
			unfetched.Unfetched = true
			c := newCarrier(t, installedVM(forest{"opt/o": aFile("o"), "etc/x": aFile("v0")}, a, b))
			c.archive(t, a, unfetched)
			c.stopsWhere(t, func() bool {
				return c.read(t, "etc/x") == "v0" && !c.what("carry/scripts") && !c.what("carry/did.installs") && !c.what("carry.done")
			}, func(s string) {
				c.put(t, "etc/x", "v1")
				c.archive(t, a, unfetched)
				if out, code := c.carry(t); code != 0 || !strings.Contains(out, "\ndevvm-carry waiting 1\n") {
					t.Fatalf("stopped at %s, exit %d:\n%s", s, code, out)
				}
				if r := c.report(t); strings.Contains(r, "/etc/x: a package's script has changed it") && !now {
					t.Fatalf("stopped at %s, the user's edit is named a script's:\n%s", s, r)
				}
				c.archive(t, a, b)
			}, func(s string) {
				c.whole(t)
				if c.read(t, "etc/x") != "v1" && !asideAs(t, c, "x", "v1") {
					t.Fatalf("stopped at %s, the user's v1 is gone: /etc/x is %q\n%s", s, c.read(t, "etc/x"), c.report(t))
				}
			})
		})
	}
}

// The new stack's own version that the first run puts beside the user's
// edited file is nobody's, also after a stop before the scripts.
func TestCarryBesideIsNobodys(t *testing.T) {
	t.Parallel()
	a := deb{Name: "a", Version: "1", Files: map[string]string{"usr/bin/a": "a"}, Writes: "etc/git.conf.dpkg-dist"}
	b := deb{Name: "b", Version: "1", Files: map[string]string{"usr/bin/b": "b"}}
	c := newCarrier(t, installedVM(forest{"opt/o": aFile("o"), "etc/git.conf": aFile("git 1\nmine\n")}, a, b))
	c.archive(t, a, b)
	c.stopsWhere(t, func() bool {
		return c.read(t, "etc/git.conf.dpkg-dist") == "git 2\n" && !c.what("carry/scripts") && !c.what("carry/did.installs") && !c.what("carry.done")
	}, func(string) {
		c.archive(t, a, b)
		c.whole(t)
	}, func(s string) {
		if r := c.report(t); strings.Contains(r, "/etc/git.conf.dpkg-dist") {
			t.Fatalf("stopped at %s, the stack's git.conf.dpkg-dist is named:\n%s", s, r)
		}
	})
}

// The user's edit to their file while a later run is stopped before its
// scripts is theirs for sure.
func TestCarryLaterEditBeforeTheScripts(t *testing.T) {
	t.Parallel()
	a := deb{Name: "a", Version: "1", Files: map[string]string{"usr/bin/a": "a"}}
	b := deb{Name: "b", Version: "1", Files: map[string]string{"usr/bin/b": "b"}, Writes: "etc/x"}
	c := laterRuns(t, a, b, "v1")
	c.archive(t, a, b)
	c.stopsWhere(t, func() bool {
		return c.what("carry/later") && !c.what("carry/scripts") && !c.what("carry/did.installs") && !c.what("carry.done")
	}, func(string) {
		c.put(t, "etc/x", "v2")
		c.archive(t, a, b)
		c.whole(t)
	}, func(s string) {
		if !asideAs(t, c, "x", "v2") || !strings.Contains(c.report(t), "/etc/x: a package's script has changed or deleted it, so") {
			t.Fatalf("stopped at %s, the user's v2 isn't named theirs:\n%s", s, c.report(t))
		}
	})
}

// A file that the plan puts in place is the user's whatever a package's
// list says of it, also after a stop before the scripts.
func TestCarryPlannedLikeShipped(t *testing.T) {
	t.Parallel()
	a := deb{Name: "a", Version: "1", Files: map[string]string{"usr/bin/a": "a"}}
	b := deb{Name: "b", Version: "1", Files: map[string]string{"usr/bin/b": "b"}, Writes: "etc/q.conf"}
	unfetched := b
	unfetched.Unfetched = true
	c := newCarrier(t, installedVM(forest{"opt/o": aFile("o"), "etc/q.conf": aFile("q\n")}, a, b))
	status := c.read(t, "var/lib/dpkg/status")
	c.put(t, "var/lib/dpkg/status", strings.TrimRight(status, "\n")+"\n\nPackage: z\nStatus: install ok installed\nArchitecture: all\nVersion: 1\nConffiles:\n /etc/q.conf "+md5Of("q\n")+"\n")
	c.archive(t, a, unfetched)
	c.stopsWhere(t, func() bool {
		return c.read(t, "etc/q.conf") == "q\n" && !c.what("carry/scripts") && !c.what("carry/did.installs") && !c.what("carry.done")
	}, func(s string) {
		c.archive(t, a, unfetched)
		if out, code := c.carry(t); code != 0 || !strings.Contains(out, "\ndevvm-carry waiting 1\n") {
			t.Fatalf("stopped at %s, exit %d:\n%s", s, code, out)
		}
		c.archive(t, a, b)
	}, func(s string) {
		c.whole(t)
		if !asideAs(t, c, "q.conf", "q\n") {
			t.Fatalf("stopped at %s, the user's q.conf is gone\n%s", s, c.report(t))
		}
	})
}

// A file of settings that an upgrade between runs left just as its package
// ships it is the package's, so a script that changes it puts nothing aside.
func TestCarryShippedSettings(t *testing.T) {
	t.Parallel()
	a := deb{Name: "a", Version: "1", Files: map[string]string{"usr/bin/a": "a"}, Writes: "etc/z.conf"}
	b := deb{Name: "b", Version: "1", Files: map[string]string{"usr/bin/b": "b"}}
	c := laterRuns(t, a, b, "")
	// What the user's own apt upgrade between the runs did.
	c.put(t, "etc/z.conf", "z\n")
	status := c.read(t, "var/lib/dpkg/status")
	c.put(t, "var/lib/dpkg/status", strings.TrimRight(status, "\n")+"\n\nPackage: z\nStatus: install ok installed\nArchitecture: all\nVersion: 2\nConffiles:\n /etc/z.conf "+md5Of("z\n")+"\n")
	// A link made since that leads nowhere has no sum, and doesn't keep the others from theirs.
	must(t, os.Symlink("/nowhere", filepath.Join(c.root, "etc/dangling")))
	c.archive(t, a, b)
	c.whole(t)
	if got, r := c.at(t, carryAside+"/etc/z.conf"), c.report(t); got != "" || strings.Contains(r, "/etc/z.conf") {
		t.Errorf("the package's own settings are aside as %q:\n%s", got, r)
	}
}

// A file that both the user and the machine write, which the new system had
// changed before the plan's copy could go in place, isn't taken for the
// user's for sure when a package's script rewrites it: the user's copy goes
// aside.
func TestCarryMixedThatCouldntGoIn(t *testing.T) {
	t.Parallel()
	a := deb{Name: "a", Version: "1", Files: map[string]string{"usr/bin/a": "a"}, Writes: "etc/hosts"}
	b := deb{Name: "b", Version: "1", Files: map[string]string{"usr/bin/b": "b"}}
	c := newCarrier(t, installedVM(forest{"opt/o": aFile("o"), "etc/hosts": aFile("127.0.0.1 localhost\n10.0.0.1 db\n")}, a, b))
	c.put(t, "etc/hosts", "127.0.0.1 localhost\n10.0.0.9 system\n")
	c.archive(t, a, b)
	c.whole(t)
	if !asideAs(t, c, "hosts", "127.0.0.1 localhost\n10.0.0.1 db\n") {
		t.Errorf("the user's hosts isn't aside: %q\n%s", c.at(t, carryAside+"/etc/hosts"), c.report(t))
	}
	// The user can change it before the carry first runs too, so it may be theirs, and never is for sure.
	if r := c.report(t); strings.Contains(r, "/etc/hosts: a package's script has changed or deleted it, so") {
		t.Errorf("the system's hosts is named the user's for sure:\n%s", r)
	}
}

// After the first run stopped once its installs were done, and its record is
// gone, what the plan put in place may be the user's, and isn't flagged plan
// for a later run.
func TestCarryPlannedWithoutARecordAfterTheScripts(t *testing.T) {
	t.Parallel()
	a := deb{Name: "a", Version: "1", Files: map[string]string{"usr/bin/a": "a"}}
	b := deb{Name: "b", Version: "1", Files: map[string]string{"usr/bin/b": "b"}}
	unfetched := b
	unfetched.Unfetched = true
	c := newCarrier(t, installedVM(forest{"opt/o": aFile("o"), "etc/x": aFile("v0")}, a, b))
	c.archive(t, a, unfetched)
	c.stopsWhere(t, func() bool {
		return c.what("carry/did.installs") && !c.what("carry.done")
	}, func(s string) {
		_ = os.Remove(filepath.Join(c.root, carryMove, "carry/etc.rec"))
		c.archive(t, a, unfetched)
		if out, code := c.carry(t); code != 0 || !strings.Contains(out, "\ndevvm-carry waiting 1\n") {
			t.Fatalf("stopped at %s, exit %d:\n%s", s, code, out)
		}
	}, func(s string) {
		if rec := c.read(t, carryMove+"/carry/etc.rec"); !strings.Contains(rec, "\tmaybe\t./etc/x\n") {
			t.Fatalf("stopped at %s, /etc/x isn't one that may be the user's:\n%s", s, rec)
		}
	})
}

// A link that the user makes while a later run is stopped after its scripts
// began, or before that run, is still theirs in the run after, where a
// package's script puts a file in its place.
func TestCarryLinkKeptOverRuns(t *testing.T) {
	t.Parallel()
	a := deb{Name: "a", Version: "1", Files: map[string]string{"usr/bin/a": "a"}}
	b := deb{Name: "b", Version: "1", Files: map[string]string{"usr/bin/b": "b"}, Writes: "etc/l", Replaces: true}
	unfetched := b
	unfetched.Unfetched = true
	link := func(t *testing.T, c *carrier) {
		t.Helper()
		must(t, os.Symlink("/srv/mine", filepath.Join(c.root, "etc/l")))
	}
	last := func(t *testing.T, c *carrier) {
		t.Helper()
		c.archive(t, a, b)
		c.whole(t)
		if !asideAs(t, c, "l", "/srv/mine") {
			t.Fatalf("the user's link is gone: %q\n%s", c.at(t, "etc/l"), c.report(t))
		}
	}
	t.Run("before", func(t *testing.T) {
		t.Parallel()
		c := laterRuns(t, a, b, "")
		link(t, c)
		if out, code := c.carry(t); code != 0 || !strings.Contains(out, "\ndevvm-carry waiting 1\n") {
			t.Fatalf("exit %d:\n%s", code, out)
		}
		last(t, c)
	})
	t.Run("stopped", func(t *testing.T) {
		t.Parallel()
		c := laterRuns(t, a, b, "")
		c.stopsWhere(t, func() bool {
			return c.what("carry/later") && c.what("carry/scripts") && !c.what("carry/did.installs") && !c.what("carry.done")
		}, func(s string) {
			link(t, c)
			c.archive(t, a, unfetched)
			if out, code := c.carry(t); code != 0 || !strings.Contains(out, "\ndevvm-carry waiting 1\n") {
				t.Fatalf("stopped at %s, exit %d:\n%s", s, code, out)
			}
		}, func(string) { last(t, c) })
	})
}

// A file that goes while /etc is read has it read again.
func TestCarryEtcFileGoes(t *testing.T) {
	t.Parallel()
	c := newCarrier(t, installedVM(forest{"opt/o": aFile("o")}, sl, libsl))
	c.put(t, "etc/gone", "here")
	sum := c.behind(t, "sha256sum")
	// It goes once the list that has it is made, before it's read.
	c.fake(t, "sha256sum", `case " $* " in *" ./etc/gone "*) [ -e "$T/went" ] || { /bin/rm -f "$R/etc/gone"; : > "$T/went"; } ;; esac
exec `+sum+` "$@"`)
	c.archive(t, sl, libsl)
	c.whole(t)
	if _, err := os.Stat(filepath.Join(c.dir, "went")); err != nil {
		t.Fatal("nothing went")
	}
}

// An edit that the user makes, while the first run is stopped before the
// plan's copy is in place, to what's there, is in place or aside after a
// script writes the file: over the stack's own file, or where it had none.
func TestCarryEditBeforeSettle(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, file, old, there, edit string }{
		{"edit", "git.conf", "git 1\nmine\n", "git 2\n", "git 2\nuser later\n"},
		{"new", "x", "v0", "", "v1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := deb{Name: "a", Version: "1", Files: map[string]string{"usr/bin/a": "a"}, Writes: "etc/" + tc.file}
			b := deb{Name: "b", Version: "1", Files: map[string]string{"usr/bin/b": "b"}}
			c := newCarrier(t, installedVM(forest{"opt/o": aFile("o"), "etc/" + tc.file: aFile(tc.old)}, a, b))
			c.archive(t, a, b)
			c.stopsWhere(t, func() bool {
				return c.what("carry/etc.rec") && c.read(t, "etc/"+tc.file) == tc.there && !c.what("carry/scripts") && !c.what("carry.done")
			}, func(string) {
				c.put(t, "etc/"+tc.file, tc.edit)
				c.archive(t, a, b)
				c.whole(t)
			}, func(s string) {
				if c.read(t, "etc/"+tc.file) != tc.edit && !asideAs(t, c, tc.file, tc.edit) {
					t.Fatalf("stopped at %s, the user's edit is gone: /etc/%s is %q\n%s", s, tc.file, c.read(t, "etc/"+tc.file), c.report(t))
				}
				if !asideAs(t, c, tc.file, tc.old) {
					t.Fatalf("stopped at %s, the old system's /etc/%s isn't aside\n%s", s, tc.file, c.report(t))
				}
				// What came there before the plan's copy could be the system's, so it may be the user's.
				if r := c.report(t); asideAs(t, c, tc.file, tc.edit) && !strings.Contains(r, "/etc/"+tc.file+": a package's script has changed or deleted it, and it may be yours, so") {
					t.Fatalf("stopped at %s, the edit isn't aside as one that may be the user's:\n%s", s, r)
				}
			})
		})
	}
}

// An edit of a file that the plan put in place, while the first run is
// stopped before its scripts, is the user's also when the record is gone.
func TestCarryEditOfThePlannedWithoutARecord(t *testing.T) {
	t.Parallel()
	a := deb{Name: "a", Version: "1", Files: map[string]string{"usr/bin/a": "a"}, Writes: "etc/x"}
	b := deb{Name: "b", Version: "1", Files: map[string]string{"usr/bin/b": "b"}}
	c := newCarrier(t, installedVM(forest{"opt/o": aFile("o"), "etc/x": aFile("v0")}, a, b))
	c.archive(t, a, b)
	c.stopsWhere(t, func() bool {
		return c.read(t, "etc/x") == "v0" && !c.what("carry/scripts") && !c.what("carry/did.installs") && !c.what("carry.done")
	}, func(string) {
		c.put(t, "etc/x", "v1")
		_ = os.Remove(filepath.Join(c.root, carryMove, "carry/etc.rec"))
		c.archive(t, a, b)
		c.whole(t)
	}, func(s string) {
		if c.read(t, "etc/x") != "v1" && !asideAs(t, c, "x", "v1") {
			t.Fatalf("stopped at %s, the user's v1 is gone: /etc/x is %q\n%s", s, c.read(t, "etc/x"), c.report(t))
		}
	})
}

// The user's link below /etc leads to a file of a package that waits, so the
// first run puts it in place at its second settle, after its scripts. A
// later run's script of that package replaces the link: it's aside.
func TestCarrySecondSettleLinkLater(t *testing.T) {
	t.Parallel()
	a := deb{Name: "a", Version: "1", Files: map[string]string{"usr/bin/a": "a"}}
	b := deb{Name: "b", Version: "1", Files: map[string]string{"opt/b/x": "x"}, Writes: "etc/l", Replaces: true}
	c := newCarrier(t, installedVM(forest{"opt/o": aFile("o"), "etc/l": aLink("/opt/b/x")}, a, b))
	must(t, os.WriteFile(filepath.Join(c.dir, updateFile), []byte(offline), 0o600))
	if out, code := c.carry(t); code != 0 || !strings.Contains(out, "\ndevvm-carry waiting 2\n") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	must(t, os.Remove(filepath.Join(c.dir, updateFile)))
	c.archive(t, a, b)
	c.whole(t)
	if !asideAs(t, c, "l", "/opt/b/x") {
		t.Fatalf("the user's link is gone: %q\n%s", c.at(t, "etc/l"), c.report(t))
	}
}

// The user's new /etc/y can't go in place at the first settle, as something
// came there while the first run was stopped before it; a's script deletes
// that, so the second settle puts the user's in place. A later run's script
// of b writes /etc/y: the user's is aside.
func TestCarrySecondSettleFileLater(t *testing.T) {
	t.Parallel()
	a := deb{Name: "a", Version: "1", Files: map[string]string{"usr/bin/a": "a"}, Deletes: "etc/y"}
	b := deb{Name: "b", Version: "1", Files: map[string]string{"usr/bin/b": "b"}, Writes: "etc/y"}
	unfetched := b
	unfetched.Unfetched = true
	c := newCarrier(t, installedVM(forest{"opt/o": aFile("o"), "etc/y": aFile("mine")}, a, b))
	c.archive(t, a, unfetched)
	c.stopsWhere(t, func() bool {
		return c.what("carry/staged") && !c.what("carry/scripts") && !c.what("carry/etc") && !c.what("carry.done") && c.read(t, "etc/y") != "mine"
	}, func(s string) {
		c.put(t, "etc/y", "system")
		c.archive(t, a, unfetched)
		if out, code := c.carry(t); code != 0 || !strings.Contains(out, "\ndevvm-carry waiting 1\n") {
			t.Fatalf("stopped at %s, exit %d:\n%s", s, code, out)
		}
		c.archive(t, a, b)
		c.whole(t)
	}, func(s string) {
		if !asideAs(t, c, "y", "mine") {
			t.Fatalf("stopped at %s, the user's /etc/y is gone: %q\n%s", s, c.at(t, "etc/y"), c.report(t))
		}
	})
}

// A run that stops before the first record goes on without one, and the new
// stack's own link below /etc isn't the user's: a script that replaces it
// names nothing.
func TestCarryStacksLinkWithoutARecord(t *testing.T) {
	t.Parallel()
	a := deb{Name: "a", Version: "1", Files: map[string]string{"usr/bin/a": "a"}, Writes: "etc/link", Replaces: true}
	b := deb{Name: "b", Version: "1", Files: map[string]string{"usr/bin/b": "b"}, Unfetched: true}
	c := newCarrier(t, installedVM(forest{"opt/o": aFile("o")}, a, b))
	c.archive(t, a, b)
	c.stopsWhere(t, func() bool { return c.what("carry.running") && !c.what("carry/etc.rec") && c.what("carry/planned") }, func(s string) {
		c.archive(t, a, b)
		if out, code := c.carry(t); code != 0 || !strings.Contains(out, "\ndevvm-carry waiting 1\n") {
			t.Fatalf("stopped at %s, exit %d:\n%s", s, code, out)
		}
	}, func(s string) {
		if r := c.report(t); strings.Contains(r, "/etc/link") {
			t.Fatalf("stopped at %s, the stack's link is named:\n%s", s, r)
		}
	})
}

// A file that the plan put in place, which the user deletes while the first
// run is stopped before its scripts, isn't said to be a script's doing.
func TestCarryPlacedDeletedWhileStopped(t *testing.T) {
	t.Parallel()
	a := deb{Name: "a", Version: "1", Files: map[string]string{"usr/bin/a": "a"}}
	b := deb{Name: "b", Version: "1", Files: map[string]string{"usr/bin/b": "b"}}
	c := newCarrier(t, installedVM(forest{"opt/o": aFile("o"), "etc/x": aFile("v0")}, a, b))
	c.archive(t, a, b)
	c.stopsWhere(t, func() bool {
		return c.read(t, "etc/x") == "v0" && !c.what("carry/etc") && !c.what("carry/scripts") && !c.what("carry/did.installs") && !c.what("carry.done")
	}, func(string) {
		must(t, os.Remove(filepath.Join(c.root, "etc/x")))
		c.archive(t, a, b)
		c.whole(t)
	}, func(s string) {
		if r := c.report(t); !asideAs(t, c, "x", "v0") || strings.Contains(r, "/etc/x: a package's script") {
			t.Fatalf("stopped at %s, the report says:\n%s", s, r)
		}
		c.say(t, "/etc/x: it was gone before the packages' scripts ran, so yours is in /var/lib/devvm/carried/etc/x")
	})
}

// The new stack's own file, where the plan's copy hasn't gone in place yet,
// isn't taken for the user's when the first run stopped and its record is
// gone, as nothing changed it.
func TestCarryStacksFileWithoutARecord(t *testing.T) {
	t.Parallel()
	a := deb{Name: "a", Version: "1", Files: map[string]string{"usr/bin/a": "a"}, Writes: "etc/git.conf"}
	b := deb{Name: "b", Version: "1", Files: map[string]string{"usr/bin/b": "b"}}
	c := newCarrier(t, installedVM(forest{"opt/o": aFile("o"), "etc/git.conf": aFile("git 1\nmine\n")}, a, b))
	c.archive(t, a, b)
	c.stopsWhere(t, func() bool {
		return c.what("carry/etc.rec") && c.read(t, "etc/git.conf") == "git 2\n" && !c.what("carry/scripts") && !c.what("carry.done")
	}, func(string) {
		_ = os.Remove(filepath.Join(c.root, carryMove, "carry/etc.rec"))
		c.archive(t, a, b)
		c.whole(t)
	}, func(s string) {
		if asideAs(t, c, "git.conf", "git 2\n") || !asideAs(t, c, "git.conf", "git 1\nmine\n") || c.at(t, carryAside+"/etc/git.conf.1") != "" {
			t.Fatalf("stopped at %s, what's aside isn't the user's alone:\n%s", s, c.report(t))
		}
	})
}

// The user's lines in a file that both the user and the machine write are
// aside when a package's script rewrites it, with no stop at all.
func TestCarryMixedScript(t *testing.T) {
	t.Parallel()
	a := deb{Name: "a", Version: "1", Files: map[string]string{"usr/bin/a": "a"}, Writes: "etc/environment"}
	b := deb{Name: "b", Version: "1", Files: map[string]string{"usr/bin/b": "b"}}
	c := newCarrier(t, installedVM(forest{"opt/o": aFile("o"), "etc/environment": aFile("PATH=/usr/bin\nMINE=1\n")}, a, b))
	c.archive(t, a, b)
	c.whole(t)
	if got := c.at(t, carryAside+"/etc/environment"); !strings.Contains(got, "MINE=1") {
		t.Errorf("the user's MINE=1 is gone: aside is %q, /etc/environment %q", got, c.read(t, "etc/environment"))
	}
	c.say(t, "/etc/environment: a package's script has changed or deleted it, so yours is in /var/lib/devvm/carried/etc/environment")
}

// A file that both the user and the machine write, which the user edits
// while the first run is stopped before the plan's copy is in place, is
// aside when a package's script rewrites it.
func TestCarryMixedEditedBeforeSettle(t *testing.T) {
	t.Parallel()
	a := deb{Name: "a", Version: "1", Files: map[string]string{"usr/bin/a": "a"}, Writes: "etc/environment"}
	b := deb{Name: "b", Version: "1", Files: map[string]string{"usr/bin/b": "b"}}
	c := newCarrier(t, installedVM(forest{"opt/o": aFile("o"), "etc/environment": aFile("PATH=/usr/bin\nMINE=1\n")}, a, b))
	c.archive(t, a, b)
	c.stopsWhere(t, func() bool {
		return c.what("carry/etc.rec") && !strings.Contains(c.read(t, "etc/environment"), "MINE") && !c.what("carry/scripts") && !c.what("carry.done")
	}, func(string) {
		c.put(t, "etc/environment", "LATER=1\n")
		c.archive(t, a, b)
		c.whole(t)
	}, func(s string) {
		if c.read(t, "etc/environment") != "LATER=1\n" && !asideAs(t, c, "environment", "LATER=1\n") {
			t.Fatalf("stopped at %s, the user's edit is gone: /etc/environment is %q\n%s", s, c.read(t, "etc/environment"), c.report(t))
		}
	})
}

// A first run and a later one each put the user's /etc/x aside, and the
// later one names its own copy with its own reason, though it says the same
// of where the user's copy is.
func TestCarryKeptAgainInALaterRun(t *testing.T) {
	t.Parallel()
	a := deb{Name: "a", Version: "1", Files: map[string]string{"usr/bin/a": "a"}, Writes: "etc/x"}
	b := deb{Name: "b", Version: "1", Files: map[string]string{"usr/bin/b": "b"}, Writes: "etc/x"}
	c := laterRuns(t, a, b, "v1")
	if out, code := c.carry(t); code != 0 || !strings.Contains(out, "\ndevvm-carry waiting 1\n") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	c.say(t, "/etc/x: a package's script has changed or deleted it, so yours is in /var/lib/devvm/carried/etc/x")
	c.put(t, "etc/x", "v2")
	c.archive(t, a, b)
	tried := 0
	c.stopsWhere(t, func() bool {
		// Once this run has named v2, or put it aside to name it, it doesn't again.
		return c.what("carry/later") && c.what("carry/scripts") && c.read(t, "etc/x") == "b" && !strings.Contains(c.read(t, carryMove+"/carry/named.since"), "/etc/x") &&
			!c.what("carry/keeping") && !c.what("carry/did.installs") && !c.what("carry.done")
	}, func(string) {
		c.archive(t, a, b)
		c.whole(t)
	}, func(s string) {
		if !asideAs(t, c, "x", "v2") {
			t.Fatalf("stopped at %s, the user's v2 is gone\n%s", s, c.report(t))
		}
		if c.read(t, "etc/x") != "b" {
			return
		}
		tried++
		if r := c.report(t); !strings.Contains(r, "/etc/x: it changed while the carry was stopped") {
			t.Fatalf("stopped at %s, the report doesn't say why v2 is aside:\n%s", s, r)
		}
	})
	if tried == 0 {
		t.Fatal("no stop where b's script wrote /etc/x again")
	}
}

// A stop in a later run, after its keep has put a file aside, doesn't give
// that file a second copy.
func TestCarryLaterKeepStop(t *testing.T) {
	t.Parallel()
	a := deb{Name: "a", Version: "1", Files: map[string]string{"usr/bin/a": "a"}, Writes: "etc/x"}
	b := deb{Name: "b", Version: "1", Files: map[string]string{"usr/bin/b": "b"}, Writes: "etc/x"}
	unfetched := b
	unfetched.Unfetched = true
	c := newCarrier(t, installedVM(forest{"opt/o": aFile("o"), "etc/x": aFile("v0")}, a, b))
	c.archive(t, a, unfetched)
	if out, code := c.carry(t); code != 0 || !strings.Contains(out, "\ndevvm-carry waiting 1\n") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	// What the plan put in place is flagged so only until the first run's scripts have run.
	if rec := c.read(t, carryMove+"/carry/etc.rec"); strings.Contains(rec, "\tplan\t") {
		t.Errorf("the record that a later run starts from has plan in it:\n%s", rec)
	}
	c.put(t, "etc/x", "v2")
	c.archive(t, a, b)
	c.stopsWhere(t, func() bool {
		return c.what("carry/later") && !c.what("carry.done") && asideAs(t, c, "x", "v2")
	}, func(string) {
		c.archive(t, a, b)
		c.whole(t)
	}, func(s string) {
		if got := c.at(t, carryAside+"/etc/x.2"); got != "" {
			t.Fatalf("stopped at %s, a second copy of v2: %s\n%s", s, got, c.report(t))
		}
	})
}

// A file that the plan put in place, unchanged when the first run stopped
// before its scripts, is aside once when a script writes it, and named once.
func TestCarryPlacedNamedOnce(t *testing.T) {
	t.Parallel()
	a := deb{Name: "a", Version: "1", Files: map[string]string{"usr/bin/a": "a"}, Writes: "etc/x"}
	b := deb{Name: "b", Version: "1", Files: map[string]string{"usr/bin/b": "b"}}
	c := newCarrier(t, installedVM(forest{"opt/o": aFile("o"), "etc/x": aFile("v0")}, a, b))
	c.archive(t, a, b)
	c.stopsWhere(t, func() bool {
		return c.read(t, "etc/x") == "v0" && !c.what("carry/scripts") && !c.what("carry/etc") && !c.what("carry.done")
	}, func(string) {
		c.archive(t, a, b)
		c.whole(t)
	}, func(s string) {
		var named []string
		for l := range strings.Lines(c.report(t)) {
			if strings.HasPrefix(l, "/etc/x: ") {
				named = append(named, l)
			}
		}
		if !asideAs(t, c, "x", "v0") || len(named) != 1 || c.at(t, carryAside+"/etc/x.1") != "" {
			t.Fatalf("stopped at %s, the user's v0 is aside so: %q, and %q", s, named, c.at(t, carryAside+"/etc/x.1"))
		}
	})
}

// An edit that the user makes to the new stack's own version beside their
// file, while the first run is stopped before its scripts, is theirs.
func TestCarryBesideEditedWhileStopped(t *testing.T) {
	t.Parallel()
	a := deb{Name: "a", Version: "1", Files: map[string]string{"usr/bin/a": "a"}, Writes: "etc/git.conf.dpkg-dist"}
	b := deb{Name: "b", Version: "1", Files: map[string]string{"usr/bin/b": "b"}}
	c := newCarrier(t, installedVM(forest{"opt/o": aFile("o"), "etc/git.conf": aFile("git 1\nmine\n")}, a, b))
	c.archive(t, a, b)
	c.stopsWhere(t, func() bool {
		return c.read(t, "etc/git.conf.dpkg-dist") == "git 2\n" && !c.what("carry/scripts") && !c.what("carry/did.installs") && !c.what("carry.done")
	}, func(string) {
		c.put(t, "etc/git.conf.dpkg-dist", "git 2\nmine too\n")
		c.archive(t, a, b)
		c.whole(t)
	}, func(s string) {
		if !asideAs(t, c, "git.conf.dpkg-dist", "git 2\nmine too\n") {
			t.Fatalf("stopped at %s, the user's edit is gone\n%s", s, c.report(t))
		}
	})
}

// A run killed as soon as the new stack's own version is beside the user's
// file leaves it nobody's.
func TestCarryBesideKilledAfterItsCopy(t *testing.T) {
	t.Parallel()
	a := deb{Name: "a", Version: "1", Files: map[string]string{"usr/bin/a": "a"}, Writes: "etc/git.conf.dpkg-dist"}
	b := deb{Name: "b", Version: "1", Files: map[string]string{"usr/bin/b": "b"}}
	c := newCarrier(t, installedVM(forest{"opt/o": aFile("o"), "etc/git.conf": aFile("git 1\nmine\n")}, a, b))
	mv := c.behind(t, "mv")
	c.fake(t, "mv", mv+` "$@" || exit $?
case "$*" in *git.conf.dpkg-dist*) [ -e "$T/killed" ] || { : > "$T/killed"; exit 1; } ;; esac`)
	c.archive(t, a, b)
	if _, code := c.carry(t); code == 0 {
		t.Fatal("the carry wasn't stopped")
	}
	if c.read(t, "etc/git.conf.dpkg-dist") != "git 2\n" {
		t.Fatalf("the stack's version isn't beside: %q", c.read(t, "etc/git.conf.dpkg-dist"))
	}
	c.archive(t, a, b)
	c.whole(t)
	if r := c.report(t); strings.Contains(r, "/etc/git.conf.dpkg-dist") {
		t.Fatalf("the stack's git.conf.dpkg-dist is named:\n%s", r)
	}
}

// When a later run that stopped after its scripts began, and before a's,
// puts the user's file aside as it was before them, and the copy that it
// made as it went on, each is named.
func TestCarryStoppedCopiesNamed(t *testing.T) {
	t.Parallel()
	a := deb{Name: "a", Version: "1", Files: map[string]string{"usr/bin/a": "a"}, Writes: "etc/x"}
	b := deb{Name: "b", Version: "1", Files: map[string]string{"usr/bin/b": "b"}}
	unfetched := b
	unfetched.Unfetched = true
	c := laterRuns(t, a, b, "v1")
	c.stopsWhere(t, func() bool {
		return c.what("carry/later") && c.what("carry/scripts") && c.read(t, "etc/x") == "v1" && !c.what("carry/did.installs") && !c.what("carry.done")
	}, func(s string) {
		c.put(t, "etc/x", "v2")
		c.archive(t, a, unfetched)
		if out, code := c.carry(t); code != 0 || !strings.Contains(out, "\ndevvm-carry waiting 1\n") {
			t.Fatalf("stopped at %s, exit %d:\n%s", s, code, out)
		}
	}, func(s string) {
		if !asideAs(t, c, "x", "v1") || !asideAs(t, c, "x", "v2") {
			t.Fatalf("stopped at %s, a version of the user's is gone: /etc/x is %q\n%s", s, c.read(t, "etc/x"), c.report(t))
		}
		if r := c.report(t); !strings.Contains(r, "/etc/x: it changed while the carry was stopped, by you or by a package's script, so it may be yours, and a package's script has changed it again, so") {
			t.Fatalf("stopped at %s, the copy made as the run went on isn't named:\n%s", s, r)
		}
	})
}

// A link that the user made below /etc between runs, which a package's
// script puts a file of its own in place of, is aside, also when the run
// stopped after its scripts began and the user made it lead elsewhere.
func TestCarryUsersLinkReplaced(t *testing.T) {
	t.Parallel()
	a := deb{Name: "a", Version: "1", Files: map[string]string{"usr/bin/a": "a"}}
	b := deb{Name: "b", Version: "1", Files: map[string]string{"usr/bin/b": "b"}, Writes: "etc/l", Replaces: true}
	link := func(t *testing.T, c *carrier, to string) {
		t.Helper()
		_ = os.Remove(filepath.Join(c.root, "etc/l"))
		must(t, os.Symlink(to, filepath.Join(c.root, "etc/l")))
	}
	t.Run("whole", func(t *testing.T) {
		t.Parallel()
		c := laterRuns(t, a, b, "")
		link(t, c, "/srv/one")
		c.archive(t, a, b)
		c.whole(t)
		if !asideAs(t, c, "l", "/srv/one") {
			t.Fatalf("the user's link is gone: %q\n%s", c.at(t, "etc/l"), c.report(t))
		}
		c.say(t, "/etc/l: a package's script has changed or deleted it, so yours is in /var/lib/devvm/carried/etc/l")
	})
	t.Run("stopped", func(t *testing.T) {
		t.Parallel()
		c := laterRuns(t, a, b, "")
		link(t, c, "/srv/one")
		c.archive(t, a, b)
		c.stopsWhere(t, func() bool {
			to, _ := os.Readlink(filepath.Join(c.root, "etc/l"))
			return c.what("carry/later") && c.what("carry/scripts") && to == "/srv/one" && !c.what("carry/did.installs") && !c.what("carry.done")
		}, func(string) {
			link(t, c, "/srv/two")
			c.archive(t, a, b)
			c.whole(t)
		}, func(s string) {
			if !asideAs(t, c, "l", "/srv/one") || !asideAs(t, c, "l", "/srv/two") {
				t.Fatalf("stopped at %s, a link of the user's is gone: %q\n%s", s, c.at(t, "etc/l"), c.report(t))
			}
		})
	})
}

// An edit that the user makes to their file while a later run is stopped,
// which nothing changes after, stays, and the report doesn't say that a
// script changed it again.
func TestCarryEditWhileStoppedNamed(t *testing.T) {
	t.Parallel()
	a := deb{Name: "a", Version: "1", Files: map[string]string{"usr/bin/a": "a"}}
	b := deb{Name: "b", Version: "1", Files: map[string]string{"usr/bin/b": "b"}, Writes: "etc/x"}
	unfetched := b
	unfetched.Unfetched = true
	c := laterRuns(t, a, b, "v1")
	c.stopsWhere(t, func() bool { return c.what("carry/etc") && !c.what("carry/did.installs") && !c.what("carry.done") }, func(s string) {
		c.put(t, "etc/x", "v2")
		c.archive(t, a, unfetched)
		if out, code := c.carry(t); code != 0 || !strings.Contains(out, "\ndevvm-carry waiting 1\n") {
			t.Fatalf("stopped at %s, exit %d:\n%s", s, code, out)
		}
	}, func(s string) {
		if got, r := c.read(t, "etc/x"), c.report(t); got != "v2" || strings.Contains(r, "again") {
			t.Fatalf("stopped at %s, /etc/x is %q and the report says:\n%s", s, got, r)
		}
	})
}

// A later run that stopped before its installs, and goes on once the user
// has moved a package's folder to their home, leaves that folder alone.
func TestCarryLinkAfterAStoppedLaterRun(t *testing.T) {
	t.Parallel()
	d, vm := siteVM("var/lib/sl/", forest{"opt/a": aFile("a")})
	c := newCarrier(t, vm)
	must(t, os.WriteFile(filepath.Join(c.dir, updateFile), []byte(offline), 0o600))
	waitsFor(t, c)
	must(t, os.Remove(filepath.Join(c.dir, updateFile)))
	c.archive(t, d, libsl)
	stops, restore := c.stops(t, "")
	st := filepath.Join(c.root, carryMove, "carry")
	tried := 0
	there := func(p string) bool { _, err := os.Lstat(p); return err == nil }
	for _, s := range stops {
		restore(s)
		if !there(filepath.Join(st, "later")) || there(filepath.Join(c.root, carryMove, "carry.done")) || there(filepath.Join(st, "did.installs")) || there(filepath.Join(st, "installing")) {
			continue
		}
		tried++
		folder := filepath.Join(c.root, "var/lib/sl")
		must(t, errors.Join(os.RemoveAll(folder), os.Symlink("../../home/me/site", folder)))
		c.whole(t)
		homeIs(t, c, map[string]string{"index": "mine", "new": "missing", "sub/x": "mine"})
		c.say(t, "/var/lib/sl: it leads to files of your own out of the system")
		if t.Failed() {
			t.Fatalf("stopped at %s", filepath.Base(s))
		}
	}
	if tried == 0 {
		t.Fatal("no stop between reopen and the installs")
	}
}

// A link that a package of a later run has made is the package's, also when
// the run after it goes on after a stop, and the user's link made between
// runs is theirs.
func TestCarryLaterRunsOwnLinks(t *testing.T) {
	t.Parallel()
	a := deb{Name: "a", Version: "1", Files: map[string]string{"usr/bin/a": "a"}, Links: map[string]string{"usr/bin/a2": "a", "usr/lib/systemd/system/a.service": "/dev/null"}}
	b := deb{Name: "b", Version: "1", Files: map[string]string{"usr/bin/b": "b"}}
	c := newCarrier(t, installedVM(forest{"opt/o": aFile("o")}, a, b))
	must(t, os.MkdirAll(filepath.Join(c.root, "srv/mine"), 0o755)) //nolint:gosec // G301: as the user's
	must(t, os.WriteFile(filepath.Join(c.dir, updateFile), []byte(offline), 0o600))
	if out, code := c.carry(t); code != 0 || !strings.Contains(out, "\ndevvm-carry waiting 2\n") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	must(t, os.Remove(filepath.Join(c.dir, updateFile)))
	unfetched := b
	unfetched.Unfetched = true
	c.archive(t, a, unfetched)
	if out, code := c.carry(t); code != 0 || !strings.Contains(out, "\ndevvm-carry waiting 1\n") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	must(t, os.Symlink("../srv/mine", filepath.Join(c.root, "opt/mine")))
	// One that the user restored as it was, with an old time, at a path that a's list has.
	old := filepath.Join(c.root, "usr/bin/a2")
	must(t, errors.Join(os.Remove(old), os.Symlink("../../srv/mine", old), unix.Lutimes(old, []unix.Timeval{{Sec: madeAt}, {Sec: madeAt}})))
	stops, restore := c.stops(t, "")
	// The run that didn't stop. A copy can't keep a file's change time, so the restored link is checked here.
	if mine := c.read(t, carryMove+"/carry/mine.links"); !strings.Contains(mine, "./usr/bin/a2\x00") || strings.Contains(mine, "a.service\x00") || !strings.Contains(mine, "./opt/mine\x00") {
		t.Fatalf("the user's links are %q", mine)
	}
	for _, s := range stops {
		restore(s)
		if out, code := c.carry(t); code != 0 || !strings.HasSuffix(out, "\ndevvm-carry done\n") {
			t.Fatalf("stopped at %s, exit %d:\n%s", filepath.Base(s), code, out)
		}
		if mine := c.read(t, carryMove+"/carry/mine.links"); strings.Contains(mine, "a.service\x00") || !strings.Contains(mine, "./opt/mine\x00") {
			t.Fatalf("stopped at %s, the user's links are %q", filepath.Base(s), mine)
		}
	}
}

// A link by way of /lib is one to /usr/lib, which the old layer doesn't say.
func TestCarryLinksByLib(t *testing.T) {
	t.Parallel()
	d := sl
	d.Folders = []string{"var/lib/sl"}
	d.Files = map[string]string{"usr/games/sl": "choo", "var/lib/sl/index": "the package's"}
	vm := installedVM(nil, d, libsl)
	delete(vm.changed, "var/lib/sl/index")
	vm.changed = vm.changed.with(forest{"var/lib/sl": aLink("../../bin/slstate"), "usr/bin/slstate": aDir(), "usr/bin/slstate/index": aFile("the package's")})
	c := newCarrier(t, vm)
	c.archive(t, d, libsl)
	c.whole(t)
	c.quiet(t)
}

// What a package's script does to settings that the user had changed is
// named, also when it makes them the package's own again.
func TestCarrySettingsReset(t *testing.T) {
	t.Parallel()
	for name, wrote := range map[string]string{"other": "another's", "shipped": "script"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d, script := sl, deb{Name: "script", Version: "1", Files: map[string]string{"usr/bin/script": "s"}, Writes: "etc/sl.conf", Needs: []string{"sl"}}
			d.Conf = map[string]string{"etc/sl.conf": wrote}
			c := newCarrier(t, installedVM(forest{"etc/sl.conf": aFile("mine")}, d, libsl, script))
			c.archive(t, d, libsl, script)
			c.whole(t)
			c.everyKind(t)
			c.expect(t, map[string]expect{"etc/sl.conf": {"aside", "f 644 0:0 script", "f 644 0:0 mine", "a package's script has changed it"}})
		})
	}
}

// Giving up ends what waits after a run that stopped at any command, also
// once that one had settled what waits.
func TestCarryGivesUpAfterAStop(t *testing.T) {
	t.Parallel()
	c := newCarrier(t, installedVM(forest{"opt/a": aFile("a")}, sl, libsl))
	must(t, os.WriteFile(filepath.Join(c.dir, updateFile), []byte(offline), 0o600))
	stops, restore := c.stops(t, "")
	for _, s := range stops {
		restore(s)
		if out, code := c.carry(t, "close"); code != 0 || !strings.Contains(out, "\ndevvm-carry waiting 0\n") || !strings.Contains(out, "\ndevvm-carry wait 0 0\n") {
			t.Fatalf("stopped at %s, exit %d:\n%s", filepath.Base(s), code, out)
		}
		c.everyKind(t)
		c.expect(t, map[string]expect{"usr/games/sl": {kind: "aside", aside: "f 755 0:0 choo"}, "opt/a": {kind: "place", place: "f 644 0:0 a"}})
	}
}

// A package whose first script fails by the state that its old self had
// left is tried without it, and has it again after.
func TestCarryOldStateFails(t *testing.T) {
	t.Parallel()
	d := sl
	d.Fails = "state"
	d.Files = map[string]string{"usr/games/sl": "choo", "var/lib/sl/made": "the package's", "var/lib/sl/old/in": "a folder where the user has a file", "var/lib/sl/link/in": "and a link"}
	vm := installedVM(forest{"var/lib/sl": aDir().mode(0o750), "var/lib/sl/old": aFile("old"), "var/lib/sl/link": aLink("/opt/else"), "opt/else": aDir()}, d, libsl)
	for _, p := range []string{"made", "old/in", "link/in"} {
		delete(vm.changed, "var/lib/sl/"+p)
	}
	c := newCarrier(t, vm)
	c.archive(t, d, libsl)
	c.whole(t)
	c.everyKind(t)
	c.versionsOf(t, map[string]string{"sl": "3", "libsl": "1"})
	c.expect(t, map[string]expect{
		"var/lib/sl":     {kind: "place", place: "d 750 0:0"},
		"var/lib/sl/old": {kind: "place", place: "f 644 0:0 old"},
	})
	if got := c.at(t, "var/lib/sl/made"); got != "f 644 0:0 the package's" {
		t.Errorf("what the package made is %q", got)
	}
}

// Nobody waits any longer after a later run that stopped: what it had begun
// is ended first, and what the user has is said to be where it is.
func TestCarryClosesAfterAStop(t *testing.T) {
	t.Parallel()
	d := sl
	d.Writes = "etc/gen.conf"
	c := newCarrier(t, installedVM(forest{"etc/gen.conf": aFile("mine"), "opt/a": aFile("a")}, d, libsl))
	must(t, os.WriteFile(filepath.Join(c.dir, updateFile), []byte(offline), 0o600))
	waitsFor(t, c)
	must(t, os.Remove(filepath.Join(c.dir, updateFile)))
	c.archive(t, d, libsl)
	stops, restore := c.stops(t, "")
	for _, s := range stops {
		restore(s)
		if out, code := c.carry(t, "close"); code != 0 || !strings.Contains(out, "\ndevvm-carry waiting 0\n") {
			t.Fatalf("stopped at %s, exit %d:\n%s", filepath.Base(s), code, out)
		}
		c.everyKind(t)
		if v := carryHas(t, c, "sl"); v != "3" && v != "" && v != "config-files" {
			t.Errorf("stopped at %s, dpkg has sl as %q", filepath.Base(s), v)
		}
		if c.read(t, "etc/gen.conf") != "mine" && c.at(t, carryAside+"/etc/gen.conf") != "f 644 0:0 mine" {
			t.Errorf("stopped at %s, the user's settings are gone:\n%s", filepath.Base(s), c.report(t))
		}
	}
}

// In a later run, a file that a package has overwritten and then taken away
// with it goes aside, and one that the user had deleted since doesn't.
func TestCarryLaterPackageTakesAFile(t *testing.T) {
	t.Parallel()
	bad := deb{Name: "bad", Version: "2", Files: map[string]string{"opt/bad/x": "the package's", "opt/bad/y": "the package's"}, Fails: "configure"}
	had := at(bad, "1")
	had.Files = map[string]string{"usr/bin/bad": "b"}
	c := newCarrier(t, installedVM(forest{"opt/bad/x": aFile("mine"), "opt/bad/y": aFile("mine")}, had))
	must(t, os.WriteFile(filepath.Join(c.dir, updateFile), []byte(offline), 0o600))
	if out, code := c.carry(t); code != 0 || !strings.Contains(out, "\ndevvm-carry waiting 1\n") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	must(t, os.Remove(filepath.Join(c.dir, updateFile)))
	must(t, os.Remove(filepath.Join(c.root, "opt/bad/y")))
	c.archive(t, bad)
	c.whole(t)
	c.everyKind(t)
	c.expect(t, map[string]expect{"opt/bad/x": {"aside", "", "f 644 0:0 mine", "a package's script has deleted it"}})
	if strings.Contains(c.report(t), "/opt/bad/y") {
		t.Errorf("it names what the user had deleted:\n%s", c.report(t))
	}
}

// What the user changed of a package's files, and the package has as it
// ships it, is named, at the same version and at a newer one.
func TestCarryPackagesAltered(t *testing.T) {
	t.Parallel()
	// It shares mod.py with the stack's tool, as two architectures of one package do, and dpkg wrote it once.
	const shared = "usr/lib/python3/mod.py"
	d := deb{Name: "tooling", Version: "1", Files: map[string]string{"usr/bin/tooling": "t", "usr/share/tooling/a": "a", "usr/share/tooling/b": "b", shared: carryStack("1")[shared].body}, Links: map[string]string{"usr/bin/tl": "tooling"}}
	vm := installedVM(forest{"usr/bin/tooling": aFile("t").mode(0o711), "usr/bin/tl": aLink("git"), "etc/gen.conf": aFile("mine")}, d)
	delete(vm.changed, "usr/share/tooling/b")
	delete(vm.changed, shared)
	for _, version := range []string{"1", "2"} {
		t.Run(version, func(t *testing.T) {
			t.Parallel()
			c := newCarrier(t, vm)
			now := at(d, version)
			now.Writes = "etc/gen.conf"
			c.archive(t, now)
			later := time.Now().Add(-time.Hour)
			must(t, os.Chtimes(filepath.Join(c.root, "var/lib/devvm/previous/var/lib/dpkg/info/tooling.list"), later, later))
			c.whole(t)
			c.everyKind(t)
			c.versionsOf(t, map[string]string{"tooling": version})
			c.say(t, "/usr/bin/tooling: it was root:root's with mode 711, and its package has it as root:root's with mode 755 now",
				"/usr/bin/tl: it was a link to git, and its package has its own there now",
				"/usr/share/tooling/b: you deleted it, and its package has it again")
			c.expect(t, map[string]expect{"etc/gen.conf": {"aside", "f 644 0:0 tooling", "f 644 0:0 mine", "a package's script has changed it"}})
			if strings.Contains(c.report(t), shared) {
				t.Errorf("it names the shared file:\n%s", c.report(t))
			}
		})
	}
}

// A script that hangs takes only its own package away.
func TestCarryInstallsThatHang(t *testing.T) {
	t.Parallel()
	hangs, b, d := deb{Name: "hangs", Version: "1", Files: map[string]string{"usr/bin/hangs": "h"}, Fails: "hang"},
		deb{Name: "b", Version: "1", Files: map[string]string{"usr/bin/b": "b"}}, deb{Name: "d", Version: "1", Files: map[string]string{"usr/bin/d": "d"}}
	c := newCarrier(t, installedVM(nil, hangs, b, d))
	c.archive(t, hangs, b, d)
	c.whole(t)
	c.everyKind(t)
	c.versionsOf(t, map[string]string{"hangs": "", "b": "1", "d": "1"})
	c.say(t, "package hangs 1: it isn't installed: dpkg can't install it: its script ran for an hour. ")
}

// A disk that fills up ends the run, and the next one installs them all.
func TestCarryInstallsOnAFullDisk(t *testing.T) {
	t.Parallel()
	d := sl
	d.Fails = "full"
	c := newCarrier(t, installedVM(nil, sl, libsl))
	c.archive(t, d, libsl)
	if out, code := c.carry(t); code != 79 {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	c.archive(t, sl, libsl)
	c.whole(t)
	c.versionsOf(t, map[string]string{"sl": "3", "libsl": "1"})
	c.quiet(t)
}

// What the user made or changed while a package waited isn't lost when it
// comes.
func TestCarryWaitsBesideTheUser(t *testing.T) {
	t.Parallel()
	local := deb{Name: "local", Version: "1", Files: map[string]string{"usr/bin/local": "l"}, Local: true}
	c := newCarrier(t, installedVM(forest{"etc/gen.conf": aFile("mine")}, sl, libsl, local))
	must(t, os.WriteFile(filepath.Join(c.dir, updateFile), []byte(offline), 0o600))
	if out, code := c.carry(t); code != 0 || !strings.Contains(out, "\ndevvm-carry waiting 3\n") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	must(t, os.Remove(filepath.Join(c.dir, updateFile)))
	c.put(t, "usr/games/sl", "my own build")
	c.put(t, "usr/bin/local", "my own too")
	c.put(t, "etc/gen.conf", "mine, newer")
	c.put(t, "srv/local_1.deb", "")
	d := sl
	d.Writes = "etc/gen.conf"
	c.archive(t, d, libsl, local)
	c.whole(t)
	c.everyKind(t)
	c.versionsOf(t, map[string]string{"sl": "3", "local": "1"})
	for p, want := range map[string]string{"usr/games/sl": "my own build", "usr/bin/local": "my own too", "etc/gen.conf": "mine, newer"} {
		if got := c.read(t, carryAside+"/"+p); got != want {
			t.Errorf("%s is aside as %q, want %q", p, got, want)
		}
	}
	c.say(t, "/usr/games/sl: a package that waited has one of its own there now, so yours is in /var/lib/devvm/carried/usr/games/sl",
		"/usr/bin/local: a package that waited", "/etc/gen.conf: a package's script has changed or deleted it, so yours is in /var/lib/devvm/carried/etc/gen.conf")
}

// A purge that dpkg can't do is named.
func TestCarryPurgeFails(t *testing.T) {
	t.Parallel()
	status := strings.Split(carryStack("1")["var/lib/dpkg/status"].body, "\n\n")
	vm := movedVM(forest{
		"var/lib/dpkg/status": aFile(strings.Join(slices.DeleteFunc(status, func(e string) bool { return strings.HasPrefix(strings.TrimSpace(e), "Package: tool\n") }), "\n\n")),
		"usr/bin/tool":        aGap(), "etc/tool.conf": aGap(), "var/lib/dpkg/info/tool:amd64.md5sums": aGap(), "var/lib/dpkg/info/tool:amd64.list": aGap(),
	})
	c := newCarrier(t, vm)
	must(t, os.WriteFile(filepath.Join(c.dir, unpurgedFile), nil, 0o600))
	c.whole(t)
	c.versionsOf(t, map[string]string{"tool": "config-files"})
	c.say(t, "package tool: you purged it, and dpkg can only remove it: dpkg: error processing package tool (--purge): old postrm script failed")
}

// One source of the user's that apt can't read beside the stack's goes
// aside, and the others give what they have.
func TestCarryUnreadableSource(t *testing.T) {
	t.Parallel()
	c := newCarrier(t, installedVM(forest{"etc/apt/sources.list.d/bad.list": aFile("conflicting"), "etc/apt/sources.list.d/good.list": aFile("good")}, sl, libsl))
	c.archive(t, sl, libsl)
	c.whole(t)
	c.everyKind(t)
	c.versionsOf(t, map[string]string{"sl": "3", "libsl": "1"})
	c.expect(t, map[string]expect{
		"etc/apt/sources.list.d/bad.list":  {"aside", "", "f 644 0:0 conflicting", "apt can't read its sources with it (E: Conflicting values set for option Signed-By"},
		"etc/apt/sources.list.d/good.list": {kind: "place", place: "f 644 0:0 good"},
	})
}

const (
	// The index that the folder's source lacks is one that apt does without, so it's not the reason.
	offline = "Ign:1 http://archive stable InRelease\nErr:2 file:/srv/repo ./ Translation-en\n  File not found - /srv/repo/./en.xz (2: No such file or directory)\nIgn:2 file:/srv/repo ./ Translation-en\nErr:1 http://archive stable InRelease\n  Temporary failure resolving 'archive'\nReading package lists...\nE: Failed to fetch http://archive/dists/stable/InRelease  Temporary failure resolving 'archive'\n"
	gone    = "Hit:1 http://archive stable InRelease\nErr:2 http://ppa stable Release\n  404  Not Found [IP: 10.0.0.1 80]\nE: The repository 'http://ppa stable Release' does not have a Release file.\n"
	unnamed = "Hit:1 http://archive stable InRelease\nErr:2 http://ppa stable InRelease\n  Could not resolve 'ppa'\nE: Failed to fetch http://ppa/dists/stable/InRelease  Could not resolve 'ppa'\nE: Some index files failed to download. They have been ignored, or old ones used instead.\n"
	unkeyed = "Hit:1 http://archive stable InRelease\nErr:2 http://ppa stable InRelease\n  The following signatures couldn't be verified because the public key is not available: NO_PUBKEY 0123456789ABCDEF\nE: The repository 'http://ppa stable InRelease' is not signed.\n"
)

// waitsFor checks a run that ended with sl and libsl waiting.
func waitsFor(t *testing.T, c *carrier) {
	t.Helper()
	out, code := c.carry(t)
	if code != 0 || !strings.Contains(out, "\ndevvm-carry waiting 2\n") || !strings.HasSuffix(out, "\ndevvm-carry done\n") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	c.everyKind(t)
	if k := c.kinds(t); k["usr/games/sl"] != "wait" || k["var/lib/dpkg/info/sl.list"] != "wait" || k["opt/a"] != "place" {
		t.Errorf("the kinds are %v", k)
	}
	if c.at(t, carryAside+"/usr/games/sl") != "" {
		t.Error("what waits is aside too")
	}
}

// A source that may answer later has its packages wait, and a later run
// installs them and leaves alone what the user changed since.
func TestCarryWaits(t *testing.T) {
	t.Parallel()
	vm := installedVM(forest{"opt/a": aFile("a"), "etc/sl.conf": aFile("mine\n"), "etc/passwd": aFile(strings.Replace(oldUsers, "/home/me:/bin/bash", "/home/me:/usr/games/sl", 1))}, sl, libsl)
	start := func(t *testing.T) *carrier {
		t.Helper()
		c := newCarrier(t, vm)
		must(t, os.WriteFile(filepath.Join(c.dir, updateFile), []byte(offline), 0o600))
		waitsFor(t, c)
		c.say(t, "package sl 3: it waits for its source, and isn't installed yet: http://archive: Temporary failure resolving 'archive'", "user me had the shell /usr/games/sl")
		must(t, os.WriteFile(filepath.Join(c.root, "opt/a"), []byte("changed since"), 0o600))
		return c
	}
	t.Run("and comes", func(t *testing.T) {
		t.Parallel()
		c := start(t)
		waitsFor(t, c)
		must(t, os.Remove(filepath.Join(c.dir, updateFile)))
		c.archive(t, sl, libsl)
		c.fake(t, "systemctl", `[ "$1" != stop ] || echo stopped > "$T/stopped"`)
		c.whole(t)
		c.everyKind(t)
		c.versionsOf(t, map[string]string{"sl": "3", "libsl": "1"})
		c.expect(t, map[string]expect{"usr/games/sl": {kind: "dpkg", place: "f 755 0:0 choo"}, "etc/sl.conf": {kind: "place", place: "f 644 0:0 mine\n"}})
		c.quiet(t)
		if c.read(t, "opt/a") != "changed since" || !strings.Contains(c.read(t, "etc/passwd"), "/home/me:/usr/games/sl\n") {
			t.Errorf("opt/a is %q, and /etc/passwd\n%s", c.read(t, "opt/a"), c.read(t, "etc/passwd"))
		}
		if _, err := os.Stat(filepath.Join(c.dir, "stopped")); err == nil {
			t.Error("a later run stopped the VM's services")
		}
	})
	t.Run("and is given up", func(t *testing.T) {
		t.Parallel()
		c := start(t)
		out, code := c.carry(t, "close")
		if code != 0 || !strings.Contains(out, "\ndevvm-carry waiting 0\n") {
			t.Fatalf("exit %d:\n%s", code, out)
		}
		c.everyKind(t)
		c.say(t, "package sl 3: it isn't installed: http://archive: Temporary failure resolving 'archive'. What the VM had of it is in /var/lib/devvm/carried")
		c.expect(t, map[string]expect{"usr/games/sl": {kind: "aside", aside: "f 755 0:0 choo"}, "opt/a": {kind: "place", place: "f 644 0:0 changed since"}})
	})
}

// A source in a folder of the VM says nothing of the network, so names that
// lead nowhere beside it aren't gone for good.
func TestCarryWaitsWithoutNames(t *testing.T) {
	t.Parallel()
	c := newCarrier(t, installedVM(nil, sl, libsl))
	must(t, os.WriteFile(filepath.Join(c.dir, updateFile), []byte("Get:1 file:/srv/repo ./ InRelease\nErr:2 http://archive stable InRelease\n  Could not resolve 'archive'\nE: Failed to fetch http://archive/dists/stable/InRelease  Could not resolve 'archive'\n"), 0o600))
	if out, code := c.carry(t); code != 0 || !strings.Contains(out, "\ndevvm-carry waiting 2\n") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	c.say(t, "package sl 3: it waits for its source, and isn't installed yet: http://archive: Could not resolve 'archive'")
}

// A source that's gone for good keeps nobody waiting, and neither does a
// package that no source has.
func TestCarrySourcesThatAreGone(t *testing.T) {
	t.Parallel()
	for name, says := range map[string]string{"404": gone, "no address": unnamed, "no key": unkeyed} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ppa := deb{Name: "ppa", Version: "1", Files: map[string]string{"usr/bin/ppa": "p"}}
			c := newCarrier(t, installedVM(nil, sl, libsl, ppa))
			c.archive(t, sl, libsl)
			must(t, os.WriteFile(filepath.Join(c.dir, updateFile), []byte(says), 0o600))
			c.whole(t)
			c.versionsOf(t, map[string]string{"sl": "3", "ppa": ""})
			c.say(t, "package ppa 1: it isn't installed: no source has it. ")
		})
	}
}

// A download that fails, and an install that fails for no package's sake,
// leave the packages waiting and the others installed.
func TestCarryWaitsForDownloads(t *testing.T) {
	t.Parallel()
	c := newCarrier(t, installedVM(nil, sl, libsl))
	d := sl
	d.Unfetched = true
	c.archive(t, d, libsl)
	out, code := c.carry(t)
	if code != 0 || !strings.Contains(out, "\ndevvm-carry waiting 1\n") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	c.versionsOf(t, map[string]string{"sl": "config-files", "libsl": "1"})
	c.archive(t, sl, libsl)
	must(t, os.WriteFile(filepath.Join(c.dir, failsFile), []byte("E: Unable to mkstemp /var/cache/apt/pkgcache.bin."), 0o600))
	if out, code = c.carry(t); code != 0 || !strings.Contains(out, "\ndevvm-carry waiting 1\n") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	c.say(t, "package sl 3: it waits for its source, and isn't installed yet: apt can't: E: Unable to mkstemp")
	must(t, os.Remove(filepath.Join(c.dir, failsFile)))
	// Another apt that has the lock, such as a stopped run's, is waited for.
	must(t, os.WriteFile(filepath.Join(c.dir, lockedFile), nil, 0o600))
	c.whole(t)
	c.versionsOf(t, map[string]string{"sl": "3", "libsl": "1"})
	c.quiet(t)
}

// Packages that a run stopped among, at any command, end as they would
// have without it, in a first run and in a later one.
func TestCarryInstallsStopped(t *testing.T) {
	t.Parallel()
	bad, up := deb{Name: "bad", Version: "1", Files: map[string]string{"usr/bin/bad": "b"}, Fails: "configure"}, deb{Name: "none", Version: "1", Files: map[string]string{"usr/bin/none": "n"}}
	debs := []deb{sl, libsl, bad, up}
	vm := installedVM(forest{"etc/sl.conf": aFile("mine\n"), "opt/a": aFile("a"), "usr/share/sl/x": aFile("x").mode(0o600)}, debs...)
	for _, later := range []bool{false, true} {
		t.Run(map[bool]string{false: "first", true: "later"}[later], func(t *testing.T) {
			t.Parallel()
			start := func() *carrier {
				c := newCarrier(t, vm)
				if later {
					must(t, os.WriteFile(filepath.Join(c.dir, updateFile), []byte(offline), 0o600))
					c.carry(t)
					must(t, os.Remove(filepath.Join(c.dir, updateFile)))
				}
				c.archive(t, sl, libsl, bad)
				return c
			}
			c := start()
			c.whole(t)
			c.versionsOf(t, map[string]string{"sl": "3", "libsl": "1", "bad": "", "none": ""})
			c.say(t, "/usr/share/sl/x: it was root:root's with mode 600, and its package has it as root:root's with mode 644 now")
			want := c.shape(t)
			c = start()
			stops, restore := c.stops(t, "")
			for _, s := range stops {
				restore(s)
				c.whole(t)
				if got := c.shape(t); got != want {
					t.Fatalf("stopped at %s, it ends with\n%s\nand without\n%s", filepath.Base(s), missing(got, want), missing(want, got))
				}
			}
		})
	}
}

// What root installed in Nix is in the new profile, or has a root of its
// own when it can't be.
func TestCarryNix(t *testing.T) {
	t.Parallel()
	const installs = "hello-2.12 " + nixHello + " " + nixHelloMan + "\nripgrep-14.1 " + nixRg + "\n"
	for name, tc := range map[string]struct {
		modern bool
		root   string // nix-root
		change func(t *testing.T, c *carrier)
		has    []string
		says   []string
		roots  []string
	}{
		"nix-env":     {false, installs, nil, []string{nixHello, nixHelloMan, nixRg}, nil, nil},
		"nix profile": {true, installs, nil, []string{nixHello, nixHelloMan, nixRg}, nil, nil},
		"a name that's there": {
			false, "nix-2.9 " + nixRg + "\n", nil, nil,
			[]string{"nix-2.9 in root's Nix profile: it isn't in the new one: the new profile has another one of that name. Nix keeps " + nixRg},
			[]string{"nix-2.9"},
		},
		"a path that's gone": {
			false, "gone-1 /nix/store/55555555555555555555555555555555-gone-1\n", nil, nil,
			[]string{"gone-1 in root's Nix profile: /nix/store/55555555555555555555555555555555-gone-1 isn't there any more"},
			nil,
		},
		"a Nix that fails": {
			true, installs, func(t *testing.T, c *carrier) {
				t.Helper()
				must(t, os.WriteFile(filepath.Join(c.dir, "nix.fails"), nil, 0o600))
			}, nil,
			[]string{"ripgrep-14.1 in root's Nix profile: it isn't in the new one: Nix can't: error: it's broken. "},
			[]string{"hello-2.12", "hello-2.12.1", "ripgrep-14.1"},
		},
		"no Nix": {
			false, installs, func(t *testing.T, c *carrier) {
				t.Helper()
				must(t, os.Remove(filepath.Join(c.root, "nix/var/nix/profiles/default")))
			}, nil,
			[]string{"ripgrep-14.1 in root's Nix profile: it isn't in the new one: the new system has no Nix of root's. "},
			[]string{"hello-2.12", "hello-2.12.1", "ripgrep-14.1"},
		},
		"what isn't a store path": {false, "x /etc/passwd\ny /nix/store/../../etc\n--z " + nixRg + "\n", nil, nil, nil, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newCarrier(t, movedVM(forest{nixRoot: aLink("profile-9-link")}))
			carryNixed(t, c, tc.modern)
			c.put(t, carryMove+"/nix-root", tc.root)
			if tc.change != nil {
				tc.change(t, c)
			}
			c.whole(t)
			in := carryInNix(t, c)
			for _, p := range append(tc.has, nixItself) {
				if !strings.Contains(in, p) {
					t.Errorf("%s isn't in the profile:\n%s", p, in)
				}
			}
			if len(tc.has) == 0 && strings.Contains(in, nixRg) {
				t.Errorf("the profile has\n%s", in)
			}
			if len(tc.says) == 0 {
				c.quiet(t)
			}
			c.say(t, tc.says...)
			for _, r := range tc.roots {
				if got := c.at(t, "nix/var/nix/gcroots/devvm-carried/"+r); !strings.HasPrefix(got, "l 0:0 /nix/store/") {
					t.Errorf("the root %s is %q", r, got)
				}
			}
		})
	}
}
