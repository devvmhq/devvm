package assets

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The cases of what the carry's mutation run found that only a stop shows:
// each goes on from every stop where the line it's for matters.

// A file of the user's below /etc that the plan's copy couldn't put in
// place, as the new system had made one there, and that goes in once the
// user deletes that one while the run is stopped after its scripts began,
// is the user's when a package's script changes it in the next run.
func TestCarryPlanPathFreedAfterTheScripts(t *testing.T) {
	t.Parallel()
	u := stopCase(t)
	f := newPlanPathFreed()
	c, after, restore := f.firstStops(t, u, false)
	u.each(t, after, func(t *testing.T, s string) {
		restore(s)
		must(t, os.Remove(filepath.Join(c.root, "etc/x")))
		c.archive(t, f.a, f.unfetched)
		if out, code := c.carry(t); code != 0 || !strings.Contains(out, "\ndevvm-carry waiting 1\n") {
			t.Fatalf("stopped at %s, exit %d:\n%s", filepath.Base(s), code, out)
		}
		c.archive(t, f.a, f.b)
		c.whole(t)
		c.versionsOf(t, map[string]string{"a": "1", "b": "1"})
		if !asideNamed(t, c, "x", "mine\n") {
			t.Fatalf("stopped at %s, the user's /etc/x isn't aside and named: %q\n%s", filepath.Base(s), c.at(t, carryAside+"/etc/x"), c.report(t))
		}
	})
}

// The same file of the user's, put in place by the run that goes on, when
// b's source is back for that run, so b's script changes it there, and that
// run stops too: wherever it stops once b's script has changed the file,
// the run after it puts the user's aside and says it's theirs, which it
// says only by /etc as the scripts found it, joined with what settle put in
// place since (joined_etc), never by a list of what settle put in place
// that an earlier run had joined already.
func TestCarryPlanPathFreedThenStoppedAgain(t *testing.T) {
	t.Parallel()
	u := stopCase(t)
	f := newPlanPathFreed()
	c, after, _ := f.firstStops(t, u, true)
	u.each(t, after, func(t *testing.T, s string) {
		n := f.start(t)
		mxRestore(t, n, c, s)
		must(t, os.Remove(filepath.Join(n.root, "etc/x")))
		n.archive(t, f.a, f.b)
		again, restore, _ := u.then(t, n, "", 1)
		tried := 0
		for _, s2 := range again {
			restore(s2)
			if n.read(t, "etc/x") != "b" || n.what("carry/did.installs") || n.what("carry.done") {
				continue
			}
			tried++
			n.whole(t)
			n.versionsOf(t, map[string]string{"a": "1", "b": "1"})
			if !asideAs(t, n, "x", "mine\n") || !strings.Contains(n.report(t), "/etc/x: a package's script has changed it, so yours is in /var/lib/devvm/carried/etc/x") {
				t.Fatalf("stopped at %s, then at %s, the user's /etc/x isn't aside and named theirs: %q\n%s", filepath.Base(s), filepath.Base(s2), n.at(t, carryAside+"/etc/x"), n.report(t))
			}
		}
		if tried == 0 {
			t.Fatalf("stopped at %s, the run that goes on has no stop after b's script changed /etc/x", filepath.Base(s))
		}
	})
}

// planPathFreed is the VM of the cases of a file of the user's below /etc
// that the plan's copy couldn't put in place, as the new system made one
// there after the plan: a, and b, whose script writes /etc/x, and which
// waits for its source in the first run.
type planPathFreed struct {
	a, b, unfetched deb
}

// newPlanPathFreed is that VM's packages.
func newPlanPathFreed() planPathFreed {
	f := planPathFreed{
		a: deb{Name: "a", Version: "1", Files: map[string]string{"usr/bin/a": "a"}},
		b: deb{Name: "b", Version: "1", Files: map[string]string{"usr/bin/b": "b"}, Writes: "etc/x"},
	}
	f.unfetched = f.b
	f.unfetched.Unfetched = true
	return f
}

// start is a carrier of the VM, ready for its first run.
func (f planPathFreed) start(t *testing.T) *carrier {
	t.Helper()
	c := newCarrier(t, installedVM(forest{"etc/x": aFile("mine\n")}, f.a, f.b))
	c.archive(t, f.a, f.unfetched)
	return c
}

// firstStops collects the first run's stops, in which the new system makes
// /etc/x before the first mv after the plan, and returns those after the
// scripts began, before the run ended, with the new system's /etc/x: with
// joined, those of them before the installs were done, where the run that
// goes on still joins what it puts in place, one of each set of the carry's
// marks (phases), as the run that goes on from each is collected too.
func (f planPathFreed) firstStops(t *testing.T, u *stopUnits, joined bool) (c *carrier, after []string, restore func(stop string)) {
	t.Helper()
	c = f.start(t)
	stops, restore := c.stops(t, u, planPathFreedFirst)
	return c, f.freed(t, c, stops, restore, u.digests, joined), restore
}

// planPathFreedFirst is the first run's hook: the new system makes /etc/x,
// as theirs, before the first mv after the plan.
const planPathFreedFirst = `if [ "${0##*/}" = mv ] && [ ! -e "$T/planted" ]; then : > "$T/planted"; echo theirs > "$R/etc/x"; fi`

// freed is firstStops' choice among the first run's stops, which c's
// restore puts back, digests their digests.
func (f planPathFreed) freed(t *testing.T, c *carrier, stops []string, restore func(stop string), digests map[string]stopDigest, joined bool) (after []string) {
	t.Helper()
	for _, s := range stops {
		restore(s)
		if c.what("carry/scripts") && !c.what("carry.done") && c.read(t, "etc/x") == "theirs\n" && (!joined || !c.what("carry/did.installs")) {
			after = append(after, s)
		}
	}
	if joined {
		after = phases(after, digests)
	}
	if len(after) == 0 {
		t.Fatal("no stop after the scripts began")
	}
	return after
}

// The same file of the user's, where the run that goes on from a first stop
// stops too, once settle has put the user's /etc/x in place and listed it
// for joined_etc, and the run after that stops a third time: wherever the
// third stops, what the scripts found at /etc/x, theirs, which the carry
// can't tell from a version of the user's, and the user's own both end
// aside, each named in the report, as joined_etc keeps the first in S/since
// before it changes the
// copy for the scripts. The first and second runs are this case's setup:
// every first stop and every second stop with the list leave joined_etc the
// same work, so one of each is enough, and the third run's stops are its
// parts.
func TestCarryPlanPathFreedJoinStopped(t *testing.T) {
	t.Parallel()
	u := stopCase(t)
	f := newPlanPathFreed()
	c := f.start(t)
	first, restoreFirst, digests := u.then(t, c, planPathFreedFirst, 20)
	after := f.freed(t, c, first, restoreFirst, digests, true)
	n := f.start(t)
	mxRestore(t, n, c, after[0])
	must(t, os.Remove(filepath.Join(n.root, "etc/x")))
	second, restoreSecond, _ := u.then(t, n, "", 1)
	listed := ""
	for _, s := range second {
		restoreSecond(s)
		if n.what("carry/put") {
			listed = s
			break
		}
	}
	if listed == "" {
		t.Fatalf("stopped at %s, the run that goes on has no stop with settle's list for joined_etc", filepath.Base(after[0]))
	}
	m := f.start(t)
	mxRestore(t, m, n, listed)
	third, restoreThird := stopsLeast(t, u, m, "", 1)
	u.each(t, third, func(t *testing.T, s string) {
		restoreThird(s)
		m.archive(t, f.a, f.unfetched)
		if out, code := m.carry(t); code != 0 || !strings.Contains(out, "\ndevvm-carry waiting 1\n") {
			t.Fatalf("stopped at %s, exit %d:\n%s", filepath.Base(s), code, out)
		}
		m.archive(t, f.a, f.b)
		m.whole(t)
		for _, v := range []string{"theirs\n", "mine\n"} {
			if !asideNamed(t, m, "x", v) {
				t.Fatalf("stopped at %s, then at %s, then at %s, /etc/x's %q isn't aside and named:\n%s", filepath.Base(after[0]), filepath.Base(listed), filepath.Base(s), v, m.report(t))
			}
		}
	})
}

// What a later run puts aside of dpkg's records joins what the first run
// put there, wherever it stops: each package's entry once and whole, and
// no second file.
func TestCarryAsideStatusJoined(t *testing.T) {
	t.Parallel()
	t.Run("later", func(t *testing.T) {
		t.Parallel()
		u := stopCase(t)
		p := deb{Name: "p", Version: "1", Files: map[string]string{"usr/bin/p": "p"}}
		q := deb{Name: "q", Version: "1", Files: map[string]string{"usr/bin/q": "q"}}
		_, pe := ofPackage(p)
		_, qe := ofPackage(q)
		vm := installedVM(nil, q, p)
		// p's entry is the last, with no empty line after it.
		vm.changed["var/lib/dpkg/status"] = aFile(strings.TrimSuffix(vm.changed["var/lib/dpkg/status"].body, "\n"))
		unfetched := q
		unfetched.Unfetched = true
		c := newCarrier(t, vm)
		c.archive(t, unfetched)
		if out, code := c.carry(t); code != 0 || !strings.Contains(out, "\ndevvm-carry waiting 1\n") {
			t.Fatalf("exit %d:\n%s", code, out)
		}
		records := func(stop string, entries ...string) {
			t.Helper()
			if got := c.read(t, carryAside+"/var/lib/dpkg/status"); got != strings.Join(entries, "") {
				t.Fatalf("%s, carried has the records\n%s", stop, got)
			}
			if got := c.at(t, carryAside+"/var/lib/dpkg/status.1"); got != "" {
				t.Fatalf("%s, there's another file of them: %q", stop, got)
			}
		}
		records("after the first run", pe)
		stops, restore := stopsLeast(t, u, c, "", 20, "close")
		records("after the second run", pe, qe)
		u.each(t, stops, func(t *testing.T, s string) {
			restore(s)
			// Between the old file's going and the joined one's coming, the joined one is in the carry's own folder there.
			got := c.read(t, carryAside+"/var/lib/dpkg/status")
			if got == "" {
				got = c.read(t, carryAside+"/.devvm-carry/var/lib/dpkg/status")
			}
			if got != pe && got != pe+qe {
				t.Fatalf("stopped at %s, carried has the records\n%s", filepath.Base(s), got)
			}
			c.whole(t, "close")
			records("stopped at "+filepath.Base(s), pe, qe)
		})
	})
}

// Wherever a run stops as it installs a package whose files or old state
// fail, beside a link of the user's where a package has a folder, the run
// that goes on, or gives up, ends as one that never stopped, and the
// user's files are theirs.
func TestCarryFailedInstallStopped(t *testing.T) {
	t.Parallel()
	for _, fails := range []string{"unpack", "state", "state, held"} {
		for _, closing := range []bool{false, true} {
			t.Run(fails+map[bool]string{false: ", goes on", true: ", gives up"}[closing], func(t *testing.T) {
				t.Parallel()
				u := stopCase(t)
				d, vm := siteVM("var/lib/sl/", forest{"var/lib/sl": aLink("../../home/me/site")})
				// sl needs bad, so dpkg leaves it halfway when bad fails, and takes it away, the user's link with it.
				d.Needs = []string{"libsl", "bad"}
				bad := deb{Name: "bad", Version: "1", Files: map[string]string{"usr/bin/bad": "b"}, Fails: strings.TrimSuffix(fails, ", held")}
				files, entry := ofPackage(bad)
				vm.changed = vm.changed.with(files).with(forest{"var/lib/bad": aDir(), "var/lib/bad/old": aFile("old")})
				vm.changed["var/lib/dpkg/status"] = aFile(vm.changed["var/lib/dpkg/status"].body + entry)
				start := func() *carrier {
					c := newCarrier(t, vm)
					c.archive(t, bad, d, libsl)
					if fails == "state, held" {
						// Something mounted at its state's folder, which can't be moved.
						mv := c.behind(t, "mv")
						c.fake(t, "mv", `[ "$2" != "$R/var/lib/bad" ] || { echo "mv: cannot move '$2': Device or resource busy" >&2; exit 1; }
exec `+mv+` "$@"`)
					}
					return c
				}
				end := func(t *testing.T, c *carrier) {
					t.Helper()
					if !closing {
						c.whole(t)
					} else {
						c.whole(t, "close")
					}
				}
				theirs := func(t *testing.T, c *carrier, stop string) {
					t.Helper()
					homeIs(t, c, map[string]string{"index": "mine", "sub/x": "mine", "empty": ""})
					if got := c.at(t, "var/lib/sl"); got != "l 0:0 ../../home/me/site" {
						t.Fatalf("%s, the user's link is %q", stop, got)
					}
				}
				c := start()
				end(t, c)
				theirs(t, c, "without a stop")
				want := c.shape(t)
				if !strings.Contains(carryRan(t, c), "dpkg --remove ") {
					t.Fatalf("dpkg took nothing away that it had left halfway:\n%s", carryRan(t, c))
				}
				c = start()
				stops, restore := c.stops(t, u, "")
				u.each(t, stops, func(t *testing.T, s string) {
					restore(s)
					end(t, c)
					if got := c.shape(t); got != want {
						t.Fatalf("stopped at %s, it ends with\n%s\nand without\n%s", filepath.Base(s), missing(got, want), missing(want, got))
					}
					theirs(t, c, "stopped at "+filepath.Base(s))
				})
			})
		}
	}
}
