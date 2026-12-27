package assets

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The records and tools that the other cases always give whole, in another
// form, a row for each function that reads them: what the run does with each,
// ending whole and changing nothing, or naming what it couldn't do.
func TestCarryOddRecords(t *testing.T) {
	t.Parallel()
	rows := oddPackageRecords()
	maps.Copy(rows, oddChoices())
	maps.Copy(rows, oddSystemRecords())
	for name, row := range rows {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			row(t)
		})
	}
}

// oddPackageRecords are the rows of dpkg's and apt's records.
func oddPackageRecords() map[string]func(t *testing.T) {
	return map[string]func(t *testing.T){
		"restore: an architecture that isn't a name": func(t *testing.T) {
			t.Helper()
			c := newCarrier(t, installedVM(forest{"var/lib/dpkg/arch": aFile("amd64\ni386\nNot_One\n")}, sl, libsl))
			c.archive(t, sl, libsl)
			c.whole(t)
			c.versionsOf(t, map[string]string{"sl": "3"})
			if ran := carryRan(t, c); strings.Count(ran, "--add-architecture") != 1 || !strings.Contains(ran, "--add-architecture i386\n") {
				t.Errorf("dpkg was asked for\n%s", ran)
			}
			c.quiet(t)
		},
		"missing_from: what the new system has, and what it lacks": func(t *testing.T) {
			t.Helper()
			const enabled = "var/lib/systemd/deb-systemd-helper-enabled/x.service.dsh-also"
			vm := movedVM(forest{"var/lib/ucf/cache/:etc:x": aFile("old"), enabled: aFile("/etc/systemd/system/x.service\n")})
			vm.made = vm.made.with(forest{"var/lib/ucf/cache/:etc:x": aFile("new")})
			c := carried(t, vm)
			if got := c.at(t, "var/lib/ucf/cache/:etc:x"); got != "f 644 0:0 new" {
				t.Errorf("the new system's own is %q", got)
			}
			if got := c.at(t, enabled); got != "f 644 0:0 /etc/systemd/system/x.service\n" {
				t.Errorf("what it lacked is %q", got)
			}
		},
		"records: a package that the new stack has removed": func(t *testing.T) {
			t.Helper()
			vm := installedVM(nil, sl, libsl)
			// The new stack's dpkg has sl's settings, as one that was installed and removed.
			_, entry := ofPackage(sl)
			entry = strings.Replace(entry, "Status: install ok installed\n", "Status: deinstall ok config-files\n", 1)
			vm.stack = vm.stack.with(forest{
				"var/lib/dpkg/status":       aFile(vm.stack["var/lib/dpkg/status"].body + entry),
				"var/lib/dpkg/info/sl.list": aFile("/etc/sl.conf\n"), "etc/sl.conf": aFile("sl\n"),
			})
			c := newCarrier(t, vm)
			c.archive(t, sl, libsl)
			c.whole(t)
			c.versionsOf(t, map[string]string{"sl": "3", "libsl": "1"})
			c.quiet(t)
		},
		"records: a package that the new stack dropped": func(t *testing.T) {
			t.Helper()
			vm := movedVM(forest{
				"var/lib/dpkg/status": aFile(strings.Replace(carryStack("1")["var/lib/dpkg/status"].body, "Version: 5", "Version: 6", 1)), "usr/bin/tool": aFile("tool 6").mode(0o755),
				"var/lib/dpkg/info/tool:amd64.md5sums": aFile(md5Of("tool 6") + "  usr/bin/tool\n"), "var/lib/dpkg/info/tool:amd64.list": carryStack("1")["var/lib/dpkg/info/tool:amd64.list"],
				// A script that its purge would run, which a removed package's records keep.
				"var/lib/dpkg/info/tool:amd64.postrm": aFile("#!/bin/sh\n").mode(0o755),
			})
			vm.stack = withoutTool(vm.stack)
			c := carried(t, vm)
			c.versionsOf(t, map[string]string{"tool": ""})
			c.say(t, "package tool 6: the new stack doesn't have it any more")
		},
		"records: a stack's file of settings that the new one lacks": func(t *testing.T) {
			t.Helper()
			// The user held old, which the old stack had and the new one hasn't, so its settings are only in the old
			// stack: dpkg brings them as new ones.
			old := deb{Name: "old", Version: "1", Files: map[string]string{"usr/bin/old": "old"}, Conf: map[string]string{"etc/old.conf": "old\n"}}
			files, entry := ofPackage(old)
			vm := movedVM(forest{"var/lib/dpkg/status": aFile(carryStack("1")["var/lib/dpkg/status"].body + strings.Replace(entry, "install ok", "hold ok", 1))})
			vm.old = vm.old.with(files)
			vm.old["var/lib/dpkg/status"] = aFile(vm.old["var/lib/dpkg/status"].body + entry)
			c := newCarrier(t, vm)
			c.archive(t, old)
			c.whole(t)
			c.versionsOf(t, map[string]string{"old": "1 held"})
			if got := c.at(t, "etc/old.conf"); got != "f 644 0:0 old\n" {
				t.Errorf("its settings are %q", got)
			}
		},
		"records: none of a package's to restore": func(t *testing.T) {
			t.Helper()
			c := newCarrier(t, installedVM(nil, libsl))
			waitOnce(t, c, 1)
			if s := c.read(t, "var/lib/dpkg/status"); strings.Contains(s, "\n\n\n") {
				t.Errorf("dpkg's records have an empty entry:\n%s", s)
			}
		},
		"sources: a part of the new system's own that apt can't read": func(t *testing.T) {
			t.Helper()
			vm := installedVM(forest{"etc/apt/sources.list.d/mine.list": aFile("good")}, sl, libsl)
			vm.made = vm.made.with(forest{"etc/apt/sources.list.d/theirs.list": aFile("conflicting")})
			c := newCarrier(t, vm)
			c.archive(t, sl, libsl)
			if out, code := c.carry(t); code != 0 || !strings.Contains(out, "\ndevvm-carry waiting 2\n") {
				t.Fatalf("exit %d:\n%s", code, out)
			}
			c.expect(t, map[string]expect{"etc/apt/sources.list.d/mine.list": {kind: "place", place: "f 644 0:0 good"}})
			if got := c.at(t, "etc/apt/sources.list.d/theirs.list"); got != "f 644 0:0 conflicting" {
				t.Errorf("the new system's own is %q", got)
			}
			c.say(t, "package sl 3: it waits for its source, and isn't installed yet: apt can't")
		},
		"fit: nothing that apt has": func(t *testing.T) {
			t.Helper()
			c := carried(t, installedVM(nil, sl, libsl))
			if ran := carryRan(t, c); strings.Contains(ran, " install ") {
				t.Errorf("apt was asked to install nothing:\n%s", ran)
			}
		},
		"fetched: a file: source that's gone": func(t *testing.T) {
			t.Helper()
			local := sl
			local.Local = true
			c := newCarrier(t, installedVM(nil, sl, libsl))
			c.archive(t, local, libsl)
			must(t, os.WriteFile(filepath.Join(c.dir, updateFile), []byte(offline), 0o600))
			if out, code := c.carry(t); code != 0 || !strings.Contains(out, "\ndevvm-carry waiting 1\n") {
				t.Fatalf("exit %d:\n%s", code, out)
			}
			c.versionsOf(t, map[string]string{"sl": "config-files", "libsl": "1"})
			c.say(t, "package sl 3: it waits for its source, and isn't installed yet: it can't be downloaded: ")
		},
		"undeleted: a link that an upgrade leaves as it was": func(t *testing.T) {
			t.Helper()
			list := carryStack("1")["var/lib/dpkg/info/tool:amd64.list"].body + "/usr/bin/tl\n"
			tool := deb{Name: "tool", Version: "6", Files: map[string]string{"usr/bin/tool": "tool 6", "usr/lib/python3/mod.py": "mod"}, Conf: map[string]string{"etc/tool.conf": "tool\n"}, Links: map[string]string{"usr/bin/tl": "tool"}}
			vm := movedVM(forest{
				"var/lib/dpkg/status": aFile(strings.Replace(carryStack("1")["var/lib/dpkg/status"].body, "Version: 5", "Version: 6", 1)), "usr/bin/tool": aFile("tool 6").mode(0o755),
				"var/lib/dpkg/info/tool:amd64.md5sums": aFile(md5Of("tool 6") + "  usr/bin/tool\n"), "var/lib/dpkg/info/tool:amd64.list": aFile(list),
				"usr/lib/python3/mod.py": carryStack("1")["usr/lib/python3/mod.py"],
			})
			for _, f := range []forest{vm.old, vm.stack} {
				f["usr/bin/tl"], f["var/lib/dpkg/info/tool:amd64.list"] = aLink("tool"), aFile(list)
			}
			c := newCarrier(t, vm)
			c.archive(t, tool)
			c.whole(t)
			c.versionsOf(t, map[string]string{"tool": "6"})
			c.quiet(t)
		},
	}
}

// oddChoices are the rows of root's Nix profile and the alternatives.
func oddChoices() map[string]func(t *testing.T) {
	return map[string]func(t *testing.T){
		"nix_installs: no profile in the old system": func(t *testing.T) {
			t.Helper()
			c := newCarrier(t, movedVM(nil))
			carryNixed(t, c, false)
			c.put(t, carryMove+"/nix-root", "hello-2.12 "+nixHello+"\n")
			c.whole(t)
			if in := carryInNix(t, c); strings.Contains(in, nixHello) {
				t.Errorf("the profile has\n%s", in)
			}
			c.quiet(t)
		},
		"nix_installs: what isn't a store path, and a name without any": func(t *testing.T) {
			t.Helper()
			c := newCarrier(t, movedVM(forest{nixRoot: aLink("profile-9-link")}))
			carryNixed(t, c, false)
			c.put(t, carryMove+"/nix-root", "x /etc/passwd\ny /nix/store/../../etc\nlonely\n")
			c.whole(t)
			if in := carryInNix(t, c); strings.Contains(in, "/etc") {
				t.Errorf("the profile has\n%s", in)
			}
			ran, err := os.ReadFile(filepath.Join(c.dir, "nix.ran"))
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if strings.Contains(string(ran), " -i ") {
				t.Errorf("Nix was asked to install nothing:\n%s", ran)
			}
			c.quiet(t)
		},
		"nix_installs: what the new profile has": func(t *testing.T) {
			t.Helper()
			c := newCarrier(t, movedVM(forest{nixRoot: aLink("profile-9-link")}))
			carryNixed(t, c, false)
			c.put(t, carryMove+"/nix-root", "nix-2.33 "+nixItself+"\n")
			c.whole(t)
			c.quiet(t)
		},
		"alternatives: no update-alternatives": func(t *testing.T) {
			t.Helper()
			c := newCarrier(t, movedVM(forest{"var/lib/dpkg/alternatives/editor": aFile("manual\n" + stockEditor), "etc/alternatives/editor": aLink("/usr/bin/vim.tiny")}))
			must(t, os.Remove(filepath.Join(c.bin, "update-alternatives")))
			c.whole(t)
			c.quiet(t)
		},
		"choose: what isn't a whole group, a choice that the old stack had, and one that nobody made": func(t *testing.T) {
			t.Helper()
			alts := "var/lib/dpkg/alternatives/"
			vm := movedVM(forest{
				alts + "cut1": aFile("manual\n"), alts + "cut2": aFile("manual\n/usr/bin/cut2\nslave\n"),
				alts + "cut3": aFile("manual\n/usr/bin/cut3\n\n/usr/bin/nano\n"), alts + "cut4": aFile("manual\n/usr/bin/cut4\ns1\n/usr/bin/s1\n\n/usr/bin/nano\n10\n"),
				alts + "editor": aFile("auto\n" + stockEditor), "etc/alternatives/editor": aLink("/usr/bin/nano"),
				// The old stack's own choice of pager, which the new stack has made too.
				alts + "pager": aFile("manual\n" + stockPager), "etc/alternatives/pager": aLink("/usr/bin/more"),
			})
			for _, n := range []string{"cut1", "cut2", "cut3", "cut4"} {
				vm.changed["etc/alternatives/"+n] = aLink("/usr/bin/nano")
			}
			pagers := forest{"usr/bin/less": aFile("less").mode(0o755), "usr/bin/more": aFile("more").mode(0o755), alts + "pager": aFile("manual\n" + stockPager), "etc/alternatives/pager": aLink("/usr/bin/more")}
			vm.old, vm.stack = vm.old.with(pagers), vm.stack.with(pagers)
			// The new stack has a choice of editor fewer.
			vm.stack[alts+"editor"] = aFile("auto\n/usr/bin/editor\n\n/usr/bin/nano\n40\n\n")
			delete(vm.stack, "usr/bin/vim.tiny")
			c := carried(t, vm)
			c.quiet(t)
			for _, call := range c.calls(t) {
				if strings.HasPrefix(call, "update-alternatives ") {
					t.Errorf("update-alternatives was called: %s", call)
				}
			}
		},
	}
}

// oddSystemRecords are the rows of what a VM's system has beside its packages.
func oddSystemRecords() map[string]func(t *testing.T) {
	return map[string]func(t *testing.T){
		"shells: no old accounts": func(t *testing.T) {
			t.Helper()
			vm := movedVM(nil)
			delete(vm.changed, "etc/passwd")
			c := carried(t, vm)
			if r := c.report(t); strings.Contains(r, "shell") {
				t.Errorf("the report is\n%s", r)
			}
		},
		"shells: one that the user changed since the run before": func(t *testing.T) {
			t.Helper()
			vm := installedVM(forest{"etc/passwd": aFile(strings.Replace(oldUsers, "/home/me:/bin/bash", "/home/me:/usr/bin/zsh", 1))}, sl, libsl)
			vm.stack = vm.stack.with(forest{"usr/bin/zsh": aFile("zsh").mode(0o755)})
			c := newCarrier(t, vm)
			waitOnce(t, c, 2)
			if got := c.read(t, "etc/passwd"); !strings.Contains(got, "/home/me:/usr/bin/zsh\n") {
				t.Fatalf("/etc/passwd is\n%s", got)
			}
			c.put(t, "etc/passwd", strings.Replace(c.read(t, "etc/passwd"), "/home/me:/usr/bin/zsh", "/home/me:/bin/bash", 1))
			c.archive(t, sl, libsl)
			c.whole(t)
			if got := c.read(t, "etc/passwd"); !strings.Contains(got, "/home/me:/bin/bash\n") {
				t.Errorf("/etc/passwd is\n%s", got)
			}
		},
		"skeleton: no /etc/skel in the new stack": func(t *testing.T) {
			t.Helper()
			vm := movedVM(nil)
			delete(vm.stack, "etc/skel/.bashrc")
			delete(vm.stack, "etc/skel/.new2")
			c := carried(t, vm)
			c.quiet(t)
		},
		"skeleton: a home that isn't there": func(t *testing.T) {
			t.Helper()
			vm := movedVM(nil)
			delete(vm.made, "home/me")
			c := carried(t, vm)
			if got := c.at(t, "home/me"); got != "" {
				t.Errorf("the home is %q", got)
			}
		},
		"hold and units: a VM that isn't booted": func(t *testing.T) {
			t.Helper()
			vm := movedVM(forest{
				"etc/systemd/system/mine.service": aFile("[Unit]\n"), "etc/systemd/system/multi-user.target.wants/mine.service": aLink("/etc/systemd/system/mine.service"),
			})
			vm.units = "multi-user.target\ndocker.service\n"
			c := newCarrier(t, vm)
			must(t, os.Remove(filepath.Join(c.root, "run/systemd/system")))
			c.whole(t)
			if hasCall(c.calls(t), "systemctl ") {
				t.Errorf("systemctl was called:\n%s", strings.Join(c.calls(t), "\n"))
			}
		},
		"units: what isn't a link": func(t *testing.T) {
			t.Helper()
			c := carried(t, movedVM(forest{"etc/systemd/system/multi-user.target.wants/odd.service": aFile("not a link")}))
			if hasCall(c.calls(t), "systemctl start odd.service") {
				t.Errorf("systemctl was called:\n%s", strings.Join(c.calls(t), "\n"))
			}
		},
		"elsewhere: a package with no list": func(t *testing.T) {
			t.Helper()
			c := newCarrier(t, installedVM(nil, sl, libsl))
			c.archive(t, sl, libsl)
			// What dpkg can leave once it's stopped between an unpack and the list it writes after.
			must(t, os.WriteFile(filepath.Join(c.dir, midwayFile), []byte("rm -f "+shellQuote(filepath.Join(c.root, "var/lib/dpkg/info/sl.list"))+"\n"), 0o600))
			c.whole(t)
			c.versionsOf(t, map[string]string{"sl": "3"})
			c.quiet(t)
		},
		"altered: no package's file in both systems": func(t *testing.T) {
			t.Helper()
			c := carried(t, movedVM(forest{"opt/a": aFile("a")}))
			c.quiet(t)
		},
	}
}

// The old and new stacks' groups of alternatives, but for their state.
const (
	stockEditor = "/usr/bin/editor\n\n/usr/bin/nano\n40\n/usr/bin/vim.tiny\n10\n\n"
	stockPager  = "/usr/bin/pager\n\n/usr/bin/less\n50\n/usr/bin/more\n10\n\n"
)

// withoutTool is a stack without its package tool.
func withoutTool(f forest) forest {
	out := f.with(nil)
	for _, p := range []string{"usr/bin/tool", "etc/tool.conf", "usr/lib/python3/mod.py", "var/lib/dpkg/info/tool:amd64.list", "var/lib/dpkg/info/tool:amd64.md5sums"} {
		delete(out, p)
	}
	status, _, _ := strings.Cut(out["var/lib/dpkg/status"].body, "Package: tool\n")
	out["var/lib/dpkg/status"] = aFile(status)
	return out
}
