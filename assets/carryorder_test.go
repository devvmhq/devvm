package assets

import (
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The carry's outcome never depends on the order in which a folder has its
// entries, which differs between file systems, and between a tree and a copy
// of it: tmpfs lists the reverse of the order in which they were made, ext4 by
// a hash of each name. Two carriers of one VM, whose find lists each folder's
// entries by name and by name backwards (carryFindOrderEnv), leave the same
// records, report, kinds and files, byte for byte, after each of three runs:
// one whose packages wait, a later one, whose still wait, and the last.
func TestCarryFolderOrder(t *testing.T) {
	t.Parallel()
	orders := []string{"lexical", "reverse"}
	var got [][]map[string]string
	for _, order := range orders {
		got = append(got, folderOrderRuns(t, order))
	}
	for r, run := range []string{"first", "later", "last"} {
		a, b := got[0][r], got[1][r]
		paths := slices.Collect(maps.Keys(a))
		for p := range b {
			if _, ok := a[p]; !ok {
				paths = append(paths, p)
			}
		}
		slices.Sort(paths)
		for _, p := range paths {
			if a[p] != b[p] {
				t.Errorf("after the %s run, %s differs:\n%s:\n%q\n%s:\n%q", run, p, orders[0], a[p], orders[1], b[p])
			}
		}
	}
}

// Each version of a file below /etc that a run that goes on finds, after one
// that stopped once its scripts could have begun, goes below carried in the
// order that the runs found them, the tenth after the ninth, and the report
// names two files of one run by name, whatever order their folder has.
func TestCarryStoppedVersionsInOrder(t *testing.T) {
	t.Parallel()
	const last = 11
	c := newCarrier(t, movedVM(nil))
	c.env = append(c.env, carryFindOrderEnv+"=reverse")
	stopAtSync(t, c, carryMove+"/carry/scripts")
	version := func(n int) string { return fmt.Sprintf("version %d\n", n) }
	for n := 1; n <= last; n++ {
		must(t, os.WriteFile(filepath.Join(c.root, "etc/plain"), []byte(version(n)), 0o600))
		must(t, os.WriteFile(filepath.Join(c.root, "etc/moded"), []byte(version(n)), 0o600))
		stopAtSync(t, c, fmt.Sprintf("%s/carry/since/%d", carryMove, n))
	}
	c.whole(t)
	c.everyKind(t)
	if got := c.read(t, "etc/plain"); got != version(last) {
		t.Errorf("/etc/plain is %q, want %q", got, version(last))
	}
	name := carryAside + "/etc/plain"
	for n := 1; n < last; n++ {
		if got := c.at(t, name); !strings.HasSuffix(got, " "+version(n)) {
			t.Errorf("%s is %q, want %q", name, got, version(n))
		}
		name = fmt.Sprintf("%s/etc/plain.%d", carryAside, n)
	}
	if got := c.at(t, name); got != "" {
		t.Errorf("%s is there too: %q", name, got)
	}
	report := c.report(t)
	if a, b := strings.Index(report, "/etc/moded: it changed"), strings.Index(report, "/etc/plain: it changed"); a < 0 || b < a {
		t.Errorf("/etc/moded's line isn't before /etc/plain's:\n%s", report)
	}
}

// folderOrderVM is a VM with something of each list whose order the carry
// keeps: the user's files and links below /etc, two of them too big to hash,
// files where the new stack has folders, which the report names in the
// plan's order, files below the home with owners that no account has, and
// files where the new system makes something after the plan, two of them
// in a folder of carried that has files of their names already. Their names
// and the order of their names differ. Its two packages wait for their
// source until the last run.
func folderOrderVM() carryVM {
	big := strings.Repeat("big\n", 512)
	vm := installedVM(forest{
		"etc/order/c": aFile("c"), "etc/order/b": aFile("b"), "etc/order/a": aFile("a"), "etc/order/a.b": aFile("a.b"), "etc/order/a-b": aFile("a-b"),
		"etc/order/d/x": aFile("x"), "etc/order/d.x": aFile("d.x"), "etc/order/big2": aFile(big + "2"), "etc/order/big1": aFile(big + "1"),
		"etc/order/l2": aLink("b"), "etc/order/l1": aLink("a"), "etc/order/l3": aLink("c"), "etc/order/d/l": aLink("x"),
		"srv/n/c": aFile("c"), "srv/n/b": aFile("b"), "srv/n/a": aFile("a"), "srv/n/a.b": aFile("a.b"),
		"opt/c": aFile("c"), "opt/b": aFile("b"), "opt/a": aFile("a"), "opt/dir": aDir(), "opt/dir/z": aFile("z"), "opt/dir/y": aFile("y"),
	}, sl, libsl)
	vm.stack = vm.stack.with(forest{"srv/n/c": aDir(), "srv/n/b": aDir(), "srv/n/a": aDir(), "srv/n/a.b": aDir()})
	vm.made = vm.made.with(forest{
		"home/me/c": aFile("c").own("5003:5003"), "home/me/b": aFile("b").own("5002:5002"), "home/me/a": aFile("a").own("5001:5001"),
		"home/me/d": aDir().own("5004:5004"), "home/me/d/x": aFile("x").own("5005:5005"),
	})
	return vm
}

// folderOrderRuns carries folderOrderVM with find in order, and returns the
// outcome of each run (folderOrderOutcome).
func folderOrderRuns(t *testing.T, order string) []map[string]string {
	t.Helper()
	c := newCarrier(t, folderOrderVM())
	c.env = append(c.env, carryFindOrderEnv+"="+order, "DEVVM_CARRY_BIG=1", carryRecordsEnv+"="+c.dir)
	c.plant(t, carryAside, forest{"opt": aDir().mode(0o700), "opt/c": aFile("earlier c"), "opt/b": aFile("earlier b"), "opt/a": aFile("earlier a")})
	afterPlan(t, c, `for f in a b c dir; do echo new > "$R/opt/$f"; done`)
	var out []map[string]string
	waitOnce(t, c, 2)
	out = append(out, folderOrderOutcome(t, c))
	waitOnce(t, c, 2)
	out = append(out, folderOrderOutcome(t, c))
	c.archive(t, sl, libsl)
	c.whole(t)
	return append(out, folderOrderOutcome(t, c))
}

// folderOrderOutcome is what a run has left: each path below the root as at
// describes it, and each record of /etc that the runs so far put in place,
// with the harness's folder as <T>.
func folderOrderOutcome(t *testing.T, c *carrier) map[string]string {
	t.Helper()
	out := map[string]string{}
	must(t, filepath.WalkDir(c.root, func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(c.root, p)
		out[rel] = strings.ReplaceAll(c.at(t, rel), c.dir, "<T>")
		return nil
	}))
	recs := filepath.Join(c.dir, "recs")
	if _, err := os.Stat(recs); err != nil {
		return out
	}
	must(t, filepath.WalkDir(recs, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p) //nolint:gosec // G304: the harness's own folder
		rel, _ := filepath.Rel(c.dir, p)
		out[rel] = strings.ReplaceAll(string(b), c.dir, "<T>")
		return err
	}))
	return out
}
