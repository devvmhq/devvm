package assets

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/skiptest"
)

// The stop cases, the ones that stop the carry, its matrix or a slim VM's
// boot before each command and then go on from each stop, are in units: a
// part of a stop test's stops, a part of the matrix's runs or second stops,
// and a subtest of TestShimHandoverStops. carryUnitsFile lists them, with
// what each costs, and CI runs them in shards by its plan (carryPlan).

// carryShardEnv splits the stop units into shards, which CI runs in jobs
// of their own, as one runner can't run them all within a job's time: i/n
// runs the units that carryPlan(n) gives shard i, none runs none of them,
// and unset runs them all, as the gate does.
const carryShardEnv = "DEVVM_CARRY_SHARD"

// carryShardNamesEnv names a file that each stop unit adds a line to, ran or
// skip and its full name, which scripts/carry-shards.sh reads to check that
// the shards ran each unit once.
const carryShardNamesEnv = "DEVVM_CARRY_SHARD_NAMES"

// carryWeighEnv has a stop test that carryUnitsFile lacks run as one part,
// so that scripts/carry-shards.sh weigh can measure a new one.
const carryWeighEnv = "DEVVM_CARRY_WEIGH"

// carryUnitsFile is the one list of the stop units, written by
// scripts/carry-shards.sh weigh.
const carryUnitsFile = "testdata/carry-units.txt"

// The kinds of unit and of group in carryUnitsFile.
const (
	unitStop       = "stop"       // a part of a stop test's stops, and a stop test's setup and collection
	unitCase       = "case"       // a part of one of the matrix's runs or second stops
	unitShim       = "shim"       // a subtest of a slim VM's boot that stops, whole
	unitCollection = "collection" // a matrix run's or second stop's setup and collection
)

// carryUnit is a line of carryUnitsFile: a unit, its kind, its own seconds in
// an unsharded run on 4 cores of a Linux host, and the groups that a shard
// with it pays for once.
type carryUnit struct {
	name, kind string
	seconds    float64
	groups     []string
}

// carryGroup is a setup and collection that each shard with one of its
// units makes once.
type carryGroup struct {
	kind    string
	seconds float64
}

// carryUnits is carryUnitsFile, read: the shard count that weigh wrote, the
// units by name, and the groups.
type carryUnits struct {
	shards int
	units  map[string]carryUnit
	groups map[string]carryGroup
}

// parseCarryUnits reads carryUnitsFile's text.
func parseCarryUnits(text string) (*carryUnits, error) {
	u := &carryUnits{units: map[string]carryUnit{}, groups: map[string]carryGroup{}}
	for n, l := range strings.Split(strings.TrimSuffix(text, "\n"), "\n") {
		f := strings.Fields(l)
		bad := func(why string) error { return fmt.Errorf("%s:%d: %s: %q", carryUnitsFile, n+1, why, l) }
		switch {
		case len(f) == 0 || strings.HasPrefix(f[0], "#"):
		case f[0] == "shards":
			s, err := strconv.Atoi(f[len(f)-1])
			if len(f) != 2 || err != nil || s < 1 || u.shards != 0 {
				return nil, bad("want one line shards N")
			}
			u.shards = s
		case f[0] == "group":
			s, err := strconv.ParseFloat(f[min(3, len(f)-1)], 64)
			if len(f) != 4 || err != nil || s < 0 || (f[2] != unitStop && f[2] != unitCollection) {
				return nil, bad("want group NAME stop|collection SECONDS")
			}
			if _, ok := u.groups[f[1]]; ok {
				return nil, bad("a second line for the group")
			}
			u.groups[f[1]] = carryGroup{kind: f[2], seconds: s}
		default:
			s, err := strconv.ParseFloat(f[min(2, len(f)-1)], 64)
			if len(f) < 3 || err != nil || s < 0 || !slices.Contains([]string{unitStop, unitCase, unitShim}, f[1]) {
				return nil, bad("want UNIT stop|case|shim SECONDS [GROUP…]")
			}
			if _, ok := u.units[f[0]]; ok {
				return nil, bad("a second line for the unit")
			}
			x := carryUnit{name: f[0], kind: f[1], seconds: s}
			if len(f) > 3 {
				x.groups = f[3:]
			}
			u.units[f[0]] = x
		}
	}
	if u.shards == 0 {
		return nil, fmt.Errorf("%s has no shards line", carryUnitsFile)
	}
	for _, x := range u.units {
		for _, g := range x.groups {
			if _, ok := u.groups[g]; !ok {
				return nil, fmt.Errorf("%s: %s's group %s has no line of its own", carryUnitsFile, x.name, g)
			}
		}
	}
	return u, nil
}

// below is the names of the units that are name or below it, sorted.
func (u *carryUnits) below(name string) []string {
	var out []string
	for n := range u.units {
		if n == name || strings.HasPrefix(n, name+"/") {
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return out
}

// carryRun is what this process's stop units do, from carryShardEnv,
// carryWeighEnv, carryMatrixEnv and carryUnitsFile: every unit, none, or
// shard i of n.
type carryRun struct {
	spec   string // carryShardEnv's value
	none   bool
	i, n   int // shard i of n, from 1, or 0 for every unit
	weigh  bool
	full   bool // the matrix's full mode, which runs every unit of its own
	units  *carryUnits
	shard  map[string]int // each unit's shard, from 0, under i/n
	errors error          // why carryUnitsFile can't be read, which a stop unit fails with
}

// carryShardSpec reads carryShardEnv's value: "" for every unit, none, or
// shard i of n, i from 1 to n.
func carryShardSpec(spec string) (none bool, i, n int, err error) {
	switch spec {
	case "":
		return false, 0, 0, nil
	case "none":
		return true, 0, 0, nil
	}
	a, b, _ := strings.Cut(spec, "/")
	x, errI := strconv.ParseUint(a, 10, 16)
	y, errN := strconv.ParseUint(b, 10, 16)
	if errI != nil || errN != nil || x < 1 || x > y {
		return false, 0, 0, fmt.Errorf("%s=%q: want i/n, shard i of n, from 1 to n, or none", carryShardEnv, spec)
	}
	return false, int(x), int(y), nil
}

// carryRunOnce is this process's carryRun, worked out once, as every stop
// unit asks it.
var carryRunOnce = sync.OnceValues(func() (*carryRun, error) {
	r := &carryRun{spec: os.Getenv(carryShardEnv), weigh: os.Getenv(carryWeighEnv) != "", full: os.Getenv(carryMatrixEnv) != ""}
	var err error
	if r.none, r.i, r.n, err = carryShardSpec(r.spec); err != nil {
		return nil, err
	}
	b, err := os.ReadFile(carryUnitsFile)
	switch {
	case err == nil:
		r.units, err = parseCarryUnits(string(b))
	case errors.Is(err, fs.ErrNotExist) && r.weigh:
		// weigh writes the first one.
		r.units, err = &carryUnits{units: map[string]carryUnit{}, groups: map[string]carryGroup{}}, nil
	}
	if err != nil {
		r.errors = err
		return r, nil
	}
	if r.n > 0 {
		r.shard = carryPlan(r.units, r.n).shard
	}
	return r, nil
})

// here says whether the unit name, which carryUnitsFile lists, runs, and
// never for one that it doesn't under a shard.
func (r *carryRun) here(name string) bool {
	switch {
	case r.none:
		return false
	case r.n == 0:
		return true
	}
	s, ok := r.shard[name]
	return ok && s == r.i-1
}

// listed is the units of carryUnitsFile that the test name is or is above,
// and an error when there are none and this run can't go on without them:
// under a shard or none, which go by the file, and for a stop test, whose
// parts the file has, but under carryWeighEnv, which measures a new one, and
// for one of the matrix's in an unsharded run, whose units are what its
// stops give (stopCaseOf).
func (r *carryRun) listed(name string, matrix bool) ([]string, error) {
	listed := r.units.below(name)
	if len(listed) > 0 || r.weigh || matrix && r.n == 0 && !r.none {
		return listed, nil
	}
	return nil, fmt.Errorf("%s has no units in assets/%s: run scripts/carry-shards.sh weigh on a Linux host", name, carryUnitsFile)
}

// stopUnits is what stopCase decided for a test: which of its units this run
// has. A stop test's units are its parts, TestCarryStopped/part1 to partk,
// each a sequential subtest that each runs; a shim's unit and a matrix's
// part are the subtest itself (whole); and the matrix's runs and second
// stops, and TestShimHandoverStops and TestCarryMatrix themselves, are
// groups of units that their subtests decide for again.
type stopUnits struct {
	name    string
	matrix  bool // one of the matrix's, whose units an unsharded run needn't find in carryUnitsFile
	run     *carryRun
	start   time.Time
	listed  []string              // the units of carryUnitsFile that are name or below it
	parts   []bool                // a stop test's: which of its parts this run has
	places  map[string]int        // each of its stops' place among every stop its run made, by its number
	digests map[string]stopDigest // each distinct stop's digests, by its path
}

// stopCase decides which of t's units this run has, before any of t's work:
// it skips t off Linux, adds a skip line for each of its units in other
// shards to carryShardNamesEnv's file, and skips t when none is here. Each
// unit here adds its ran line when it ends, unless it skipped (ranWhenDone).
// It fails a test that the units file doesn't list, saying to run weigh.
func stopCase(t *testing.T) *stopUnits {
	t.Helper()
	return stopCaseOf(t, false)
}

// onLinuxAlone is why a test of a guest's script skips off Linux.
const onLinuxAlone = "this script runs in Linux VMs alone, so a Linux host proves it, with the tools it runs with: a Mac has another bash, sed and find, and starts processes too slowly for these tests to end within the gate's time"

// stopCaseOf is stopCase, for one of the matrix's tests too, whose units in
// an unsharded run are what its collected stops give, so a run that the
// units file lacks runs, for scripts/carry-shards.sh gate to find, rather
// than failing a mutant's run on a message no oracle gave.
func stopCaseOf(t *testing.T, matrix bool) *stopUnits {
	t.Helper()
	if runtime.GOOS != "linux" {
		skiptest.Skip(t, skiptest.GuestOffLinux(), onLinuxAlone)
	}
	r, err := carryRunOnce()
	if err != nil {
		t.Fatal(err)
	}
	u := &stopUnits{name: t.Name(), matrix: matrix, run: r, start: time.Now()}
	if matrix && r.full {
		return u
	}
	if r.errors != nil {
		t.Fatal(r.errors)
	}
	if u.listed, err = r.listed(t.Name(), matrix); err != nil {
		t.Fatal(err)
	}
	if len(u.listed) == 0 {
		return u
	}
	if !slices.ContainsFunc(u.listed, r.here) {
		for _, n := range u.listed {
			carryShardLine(t, n, false)
		}
		skiptest.Skip(t, skiptest.CarryShard(), "its units are in other shards than "+carryShardEnv+"="+r.spec)
	}
	// A stop test's parts are its units, which no subtest decides for again. A part of another shard has its
	// skip line now, and one of this run's its ran line when it ends (each).
	if k, ok := stopParts(r.units, t.Name(), u.listed); ok {
		u.parts = make([]bool, k)
		for p := range u.parts {
			n := fmt.Sprintf("%s/part%d", t.Name(), p+1)
			if u.parts[p] = r.here(n); !u.parts[p] {
				carryShardLine(t, n, false)
			}
		}
	}
	return u
}

// ranWhenDone adds t's ran line, as the unit name, when t ends, unless it skipped: a unit that skips after
// stopCase decided that it's here, such as on a tool that c.lend can't find, checked nothing, so it has no
// line, and scripts/carry-shards.sh's check fails on it as on a unit that didn't run.
func ranWhenDone(t *testing.T, name string) {
	t.Helper()
	t.Cleanup(func() {
		if t.Skipped() {
			return
		}
		if err := appendNamesLine("ran " + name + "\n"); err != nil {
			t.Error(err)
		}
	})
}

// stopParts is how many parts the stop test name has, when listed, the units
// that are it or below it, are its parts, part1 to partk, of the kind stop.
func stopParts(u *carryUnits, name string, listed []string) (int, bool) {
	for _, n := range listed {
		if u.units[n].kind != unitStop || !strings.HasPrefix(n, name+"/part") {
			return 0, false
		}
	}
	for p := 1; p <= len(listed); p++ {
		if _, ok := u.units[fmt.Sprintf("%s/part%d", name, p)]; !ok {
			return 0, false
		}
	}
	return len(listed), true
}

// stopTest is u as a stop test's: its parts, which a test the units file
// lacks under carryWeighEnv has one of.
func (u *stopUnits) stopTest(t *testing.T) []bool {
	t.Helper()
	switch {
	case u == nil:
		t.Fatal("a stop test's first line after t.Parallel() is u := stopCase(t), which this takes")
	case u.parts != nil:
	case len(u.listed) == 0 && !u.matrix:
		u.parts = []bool{true}
	default:
		t.Fatalf("%s isn't a stop test in assets/%s, whose units are its parts: run scripts/carry-shards.sh weigh", u.name, carryUnitsFile)
	}
	return u.parts
}

// whole says that t's unit is t itself, a shim's subtest or a part of the
// matrix's, and adds its ran line, which weigh's measure of it follows.
func (u *stopUnits) whole(t *testing.T) {
	t.Helper()
	if u == nil {
		t.Fatal("a stop unit's first line after t.Parallel() is stopCase(t).whole(t)")
	}
	kind := unitShim
	if u.matrix {
		kind = unitCase
	}
	switch {
	case u.run.full && u.matrix, len(u.listed) == 0:
	case len(u.listed) == 1 && u.listed[0] == u.name:
		kind = u.run.units.units[u.name].kind
	default:
		t.Fatalf("%s has units below it in assets/%s, so it isn't one: run scripts/carry-shards.sh weigh", u.name, carryUnitsFile)
	}
	ranWhenDone(t, u.name)
	t.Logf("carry-units: unit %s %s", u.name, kind)
}

// collected logs how long t's setup and collection took, from stopCase, as
// the group of its units of the kind kind: what weigh reads a group's
// seconds from.
func (u *stopUnits) collected(t *testing.T, kind string) {
	t.Helper()
	t.Logf("carry-units: group %s %s %.2f", u.name, kind, time.Since(u.start).Seconds())
}

// each runs one sequential subtest for each of u's parts that this run has,
// part1 to partk, which goes on from its share of stops: stop number k, its
// place among every stop the run made before those that are the same were
// made one (distinctStops), is in part k % parts + 1. That place, not one in
// the distinct list, as copies that differ only in their times are one only
// when the times fall in the same second, so a slower runner can keep a stop
// more, which would move every stop after it into another part.
func (u *stopUnits) each(t *testing.T, stops []string, fn func(t *testing.T, stop string)) {
	t.Helper()
	parts := u.stopTest(t)
	for p, in := range parts {
		if !in {
			continue
		}
		t.Run(fmt.Sprintf("part%d", p+1), func(t *testing.T) {
			ranWhenDone(t, fmt.Sprintf("%s/part%d", u.name, p+1))
			for _, s := range stops {
				if u.part(t, s) == p {
					fn(t, s)
				}
			}
		})
	}
}

// part is the part, from 0, of u's stop s.
func (u *stopUnits) part(t *testing.T, s string) int {
	t.Helper()
	k, ok := u.places[filepath.Base(s)]
	if !ok {
		t.Fatalf("%s isn't one of the run's stops", s)
	}
	return stopPart(k, len(u.stopTest(t)))
}

// stopPart is the part, from 0, of a stop test's stop whose place among
// every stop its run made is k, when it has parts parts: they go in turn.
func stopPart(k, parts int) int { return k % parts }

// in says whether this run has the part of u's stop s.
func (u *stopUnits) in(t *testing.T, s string) bool {
	t.Helper()
	return u.stopTest(t)[u.part(t, s)]
}

// secondStops are the second stops of the matrix's run u, by their place in
// phases, that carryUnitsFile lists: then-pI, each with its own parts.
func (u *stopUnits) secondStops() []int {
	var out []int
	for _, n := range u.listed {
		rest, ok := strings.CutPrefix(n, u.name+"/then-p")
		if !ok {
			continue
		}
		i, err := strconv.Atoi(strings.Split(rest, "/")[0])
		if err == nil && !slices.Contains(out, i) {
			out = append(out, i)
		}
	}
	slices.Sort(out)
	return out
}

// carryShardLine adds the line of the unit name to carryShardNamesEnv's
// file, if it names one: ran when in is true, skip otherwise.
func carryShardLine(t *testing.T, name string, in bool) {
	t.Helper()
	carryNamesLine(t, map[bool]string{true: "ran ", false: "skip "}[in]+name+"\n")
}

// carryNamesLine adds a line to carryShardNamesEnv's file, if it names one.
func carryNamesLine(t *testing.T, line string) {
	t.Helper()
	if err := appendNamesLine(line); err != nil {
		t.Fatal(err)
	}
}

// appendNamesLine adds line to carryShardNamesEnv's file, if it names one,
// in one write, so the parallel units' lines never mix.
func appendNamesLine(line string) error {
	f := os.Getenv(carryShardNamesEnv)
	if f == "" {
		return nil
	}
	w, err := os.OpenFile(f, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600) //nolint:gosec // G304: the file that the shard's run names
	if err != nil {
		return err
	}
	_, err = w.WriteString(line)
	return errors.Join(err, w.Close())
}

// A unit's ran line comes when it ends, and a unit that skips after its
// decision has none, so the check of the names files finds it. Not
// parallel, as it sets the names file for its own units.
func TestRanWhenDone(t *testing.T) {
	names := filepath.Join(t.TempDir(), "names")
	t.Setenv(carryShardNamesEnv, names)
	t.Run("checked", func(t *testing.T) {
		ranWhenDone(t, "TestA/part1")
		if _, err := os.Stat(names); err == nil {
			t.Error("the ran line came before the unit ended")
		}
	})
	t.Run("skipped", func(t *testing.T) {
		ranWhenDone(t, "TestA/part2")
		skiptest.NeedTool(t, "devvm-no-such-tool") // as c.lend skips
		t.Error("devvm-no-such-tool is on PATH")
	})
	b, err := os.ReadFile(names) //nolint:gosec // G304: the test's own temporary file
	must(t, err)
	if string(b) != "ran TestA/part1\n" {
		t.Errorf("the names file has %q, want the checked unit's ran line alone", b)
	}
}
