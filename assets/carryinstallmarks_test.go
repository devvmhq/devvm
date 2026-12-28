package assets

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The cases of what the carry's installs keep for a run that stops in them,
// S/installing, S/state and S/links, which go once the work they're for is
// done, and of what they hold back.

// lockDpkg has another program hold dpkg's lock for good, and the carry try
// it twice, at once.
func lockDpkg(t *testing.T, c *carrier) {
	t.Helper()
	c.env = append(c.env, "DEVVM_CARRY_WAIT=2")
	c.fake(t, "dpkg", `case $1 in
--print-architecture) echo amd64 ;;
*) echo "dpkg: error: dpkg frontend lock was locked by another process with pid 1726" >&2; exit 2 ;;
esac`)
}

// A run whose installs ended, a package's state lent and given back or a
// package failed, but with another that waits for its source, leaves no
// mark that they're still to end, so the next one, while another program
// has dpkg, waits for that package again and goes on.
func TestCarryInstallsLeaveNoMark(t *testing.T) {
	t.Parallel()
	w := deb{Name: "w", Version: "1", Files: map[string]string{"usr/bin/w": "w"}}
	unfetched := w
	unfetched.Unfetched = true
	for name, tc := range map[string]struct {
		d    deb
		want string // its version once the first run ends
	}{
		"a state lent":     {deb{Name: "st", Version: "1", Files: map[string]string{"usr/bin/st": "s"}, Fails: "state"}, "1"},
		"a package failed": {deb{Name: "bad", Version: "1", Files: map[string]string{"usr/bin/bad": "b"}, Fails: "configure"}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := tc.d
			c := newCarrier(t, installedVM(forest{"var/lib/" + d.Name: aDir(), "var/lib/" + d.Name + "/old": aFile("old")}, d, w))
			c.archive(t, d, unfetched)
			if out, code := c.carry(t); code != 0 || !strings.Contains(out, "\ndevvm-carry waiting 1\n") {
				t.Fatalf("exit %d:\n%s", code, out)
			}
			c.versionsOf(t, map[string]string{d.Name: tc.want})
			lockDpkg(t, c)
			if out, code := c.carry(t); code != 0 || !strings.Contains(out, "\ndevvm-carry waiting 1\n") {
				t.Fatalf("the next run, while another program has dpkg, ends with exit %d:\n%s", code, out)
			}
		})
	}
}

// What a run that stopped in a sweep has lent of the user's links isn't put
// back over what's in a link's place since, such as a file that the user
// made there while the run was stopped.
func TestCarryLentLinkStaysOut(t *testing.T) {
	t.Parallel()
	c := newCarrier(t, installedVM(nil, sl, libsl))
	waitOnce(t, c, 2)
	c.archive(t, sl, libsl)
	// dpkg took the link away, and the run stopped before it gave it back.
	c.put(t, carryMove+"/carry/installing", "")
	c.put(t, carryMove+"/carry/links/names", "./var/lib/sl\x00")
	must(t, os.Symlink("../../home/me/site", filepath.Join(c.root, carryMove, "carry/links/1")))
	c.put(t, "var/lib/sl", "mine\n")
	c.whole(t)
	if got := c.at(t, "var/lib/sl"); got != "f 600 0:0 mine\n" {
		t.Errorf("the user's file is %q", got)
	}
	c.versionsOf(t, map[string]string{"sl": "3", "libsl": "1"})
}

// The links that a later run's sweep gives back are those that it lent
// itself, not an earlier run's: one that the user took away between the two
// stays away.
func TestCarryLentLinksAfresh(t *testing.T) {
	t.Parallel()
	d, vm := siteVM("var/lib/sl/", forest{"var/lib/sl": aLink("../../home/me/site")})
	// sl needs bad, so dpkg leaves it halfway when bad fails, and takes it away, the user's link with it.
	d.Needs = []string{"libsl", "bad"}
	bad := deb{Name: "bad", Version: "1", Files: map[string]string{"usr/bin/bad": "b"}, Fails: "unpack"}
	w := deb{Name: "w", Version: "1", Files: map[string]string{"usr/bin/w": "w"}, Fails: "unpack"}
	files, entry := ofPackage(bad)
	more, wEntry := ofPackage(w)
	vm.changed = vm.changed.with(files).with(more)
	vm.changed["var/lib/dpkg/status"] = aFile(vm.changed["var/lib/dpkg/status"].body + entry + wEntry)
	c := newCarrier(t, vm)
	unfetched := w
	unfetched.Unfetched = true
	c.archive(t, bad, d, libsl, unfetched)
	if out, code := c.carry(t); code != 0 || !strings.Contains(out, "\ndevvm-carry waiting 1\n") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	if got := c.at(t, "var/lib/sl"); got != "l 0:0 ../../home/me/site" {
		t.Fatalf("after the first run, the user's link is %q", got)
	}
	must(t, c.remove(filepath.Join(c.root, "var/lib/sl")))
	c.archive(t, bad, d, libsl, w)
	c.whole(t)
	if got := c.at(t, "var/lib/sl"); got != "" {
		t.Errorf("the link that the user took away is back: %q", got)
	}
}

// A package whose state below /var/lib can't be lent, as something is
// mounted there, isn't tried again, as it would fail the same way.
func TestCarryUnlentStateTriedOnce(t *testing.T) {
	t.Parallel()
	bad := deb{Name: "bad", Version: "1", Files: map[string]string{"usr/bin/bad": "b"}, Fails: "state"}
	c := newCarrier(t, installedVM(forest{"var/lib/bad": aDir(), "var/lib/bad/old": aFile("old")}, bad))
	c.archive(t, bad)
	mv := c.behind(t, "mv")
	c.fake(t, "mv", `[ "$2" != "$R/var/lib/bad" ] || { echo "mv: cannot move '$2': Device or resource busy" >&2; exit 1; }
exec `+mv+` "$@"`)
	c.whole(t)
	c.versionsOf(t, map[string]string{"bad": ""})
	tries := regexp.MustCompile(`(?m)^# apt-get .* install --allow-downgrades --(no-)?remove .*\bbad=1\b`).FindAllString(c.read(t, carryMove+"/packages.log"), -1)
	if len(tries) != 1 {
		t.Errorf("apt installed bad %d times:\n%s", len(tries), strings.Join(tries, "\n"))
	}
}
