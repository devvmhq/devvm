package assets

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/skiptest"
)

// What a unit costs on GitHub's runners, per second that it takes on a
// Linux host's 4 cores, by its kind, and a group's by its own: the most that
// each kind cost per second on fedora in CI's run 51840973894. 30 for a stop
// test's parts and a shim's subtests is the envelope of shard 30, the worst
// shard GitHub ran, which they're nearly all process starts in; 9 for the
// matrix's parts and 3.5 for the collections are the 90th percentiles, over a
// shard's four parallel tests, of the matrix's cases (36) and collections
// (14), whose tar and hashing GitHub slows less (contributing/tests.md, The
// stop cases' shards).
const (
	carryStopFactor       = 30
	carryCaseFactor       = 9
	carryCollectionFactor = 3.5
)

// The most shards CI may have, and what a shard may cost at the most: half of
// go test's 25 minutes, a margin for the factors' own error on top of their
// envelope.
const (
	carryMostShards = 96
	carryShardMost  = 750
)

// carryFactor is what a second of a unit or a group of the kind costs on
// GitHub.
func carryFactor(kind string) float64 {
	switch kind {
	case unitCase:
		return carryCaseFactor
	case unitCollection:
		return carryCollectionFactor
	}
	return carryStopFactor
}

// carryPlanned is a plan of the units into shards: each unit's shard, from 0,
// and what each shard costs, its groups' setups and collections included.
type carryPlanned struct {
	shard map[string]int
	cost  []float64
}

// carryPlan puts units's units into n shards, longest processing time first:
// heaviest first, ties by name, each to the shard whose cost after it, its
// groups not yet there counted, is least, ties to the lowest. It's a plain
// function of the file, so every shard's process makes the same plan.
func carryPlan(units *carryUnits, n int) carryPlanned {
	cost := func(u carryUnit) float64 { return u.seconds * carryFactor(u.kind) }
	order := make([]carryUnit, 0, len(units.units))
	for _, u := range units.units {
		order = append(order, u)
	}
	slices.SortFunc(order, func(a, b carryUnit) int {
		return cmp.Or(cmp.Compare(cost(b), cost(a)), cmp.Compare(a.name, b.name))
	})
	p := carryPlanned{shard: make(map[string]int, len(order)), cost: make([]float64, n)}
	has := make([]map[string]bool, n)
	for s := range has {
		has[s] = map[string]bool{}
	}
	after := func(u carryUnit, s int) float64 {
		c := p.cost[s] + cost(u)
		for _, g := range u.groups {
			if !has[s][g] {
				c += units.groups[g].seconds * carryFactor(units.groups[g].kind)
			}
		}
		return c
	}
	for _, u := range order {
		best := 0
		for s := 1; s < n; s++ {
			if after(u, s) < after(u, best) {
				best = s
			}
		}
		p.cost[best] = after(u, best)
		for _, g := range u.groups {
			has[best][g] = true
		}
		p.shard[u.name] = best
	}
	return p
}

// carryCalibration, in a run of shard i of n, prints the shard's planned
// cost and its units by kind, and how long 1000 starts each of /bin/true,
// bash -c : and the test binary as the sort fake take here, so a slow
// shard's log says whether the runner started processes slowly or the plan
// was wrong. It adds the shard's planned cost and each of its units' to
// carryShardNamesEnv's file, for scripts/carry-shards.sh check to set
// beside their times.
func carryCalibration() {
	r, err := carryRunOnce()
	if err != nil || r.n == 0 || r.units == nil {
		return
	}
	plan := carryPlan(r.units, r.n)
	kinds := map[string]int{}
	lines := fmt.Sprintf("planned %.0f\n", plan.cost[r.i-1])
	for _, n := range slices.Sorted(maps.Keys(plan.shard)) {
		if u := r.units.units[n]; plan.shard[n] == r.i-1 {
			kinds[u.kind]++
			lines += fmt.Sprintf("unit %s %.0f\n", n, u.seconds*carryFactor(u.kind))
		}
	}
	if err := appendNamesLine(lines); err != nil {
		fmt.Fprintf(fakeErr(), "carry-shards: %v\n", err)
	}
	dir, err := os.MkdirTemp("", "devvm-calibration")
	if err != nil {
		fmt.Fprintf(fakeErr(), "carry-shards: %v\n", err)
		return
	}
	defer func() { _ = os.RemoveAll(dir) }()
	self, err := os.Executable()
	if err == nil {
		err = os.Symlink(self, filepath.Join(dir, "sort"))
	}
	starts := func(env []string, name string, args ...string) string {
		start := time.Now()
		for range 1000 {
			cmd := exec.Command(name, args...) //nolint:gosec,noctx // G204: the calibration's own commands, which end at once
			cmd.Env = append(os.Environ(), env...)
			if err := cmd.Run(); err != nil {
				return err.Error()
			}
		}
		return time.Since(start).Round(time.Millisecond).String()
	}
	fake := "no sort fake: " + fmt.Sprint(err)
	if err == nil {
		fake = starts([]string{fakeDirEnv + "=" + dir}, filepath.Join(dir, "sort"), "-z")
	}
	fmt.Fprintf(fakeOut(), "carry-shards: shard %d/%d plans %.0f s on GitHub (stop %d, case %d, shim %d); 1000 starts of /bin/true took %s, of bash -c : %s, of the test binary as the sort fake %s\n",
		r.i, r.n, plan.cost[r.i-1], kinds[unitStop], kinds[unitCase], kinds[unitShim], starts(nil, "/bin/true"), starts(nil, "bash", "-c", ":"), fake)
}

// carryShardCount is the fewest shards, up to carryMostShards, whose
// costliest is at most carryShardMost, and false when no count fits.
func carryShardCount(units *carryUnits) (int, bool) {
	for n := 1; n <= carryMostShards; n++ {
		if slices.Max(carryPlan(units, n).cost) <= carryShardMost {
			return n, true
		}
	}
	return 0, false
}

// carryUnitsNow is the checked-in carryUnitsFile.
func carryUnitsNow(t *testing.T) *carryUnits {
	t.Helper()
	b, err := os.ReadFile(carryUnitsFile)
	must(t, err)
	u, err := parseCarryUnits(string(b))
	must(t, err)
	return u
}

// For any count of shards that CI may have, every unit is in exactly one
// shard, no shard is empty while there are as many units, the plan is the
// same each time it's made, and a shard pays once for each group it has
// units of. A unit that the file lacks runs in no shard, and a test whose
// units the file lacks is refused, but under weigh; each stop is in one
// part of its test's, for any count of parts; and a shard that isn't i/n is
// refused.
func TestCarryShards(t *testing.T) {
	t.Parallel()
	u := carryUnitsNow(t)
	cost := func(kind string, s float64) float64 { return s * carryFactor(kind) }
	for n := 1; n <= carryMostShards; n++ {
		p := carryPlan(u, n)
		if len(p.shard) != len(u.units) || len(p.cost) != n {
			t.Fatalf("of %d shards, the plan has %d units and %d shards, of %d units", n, len(p.shard), len(p.cost), len(u.units))
		}
		count, paid := make([]int, n), make([]float64, n)
		has := make([]map[string]bool, n)
		for name, x := range u.units {
			s, ok := p.shard[name]
			if !ok || s < 0 || s >= n {
				t.Fatalf("of %d shards, %s is in %d", n, name, s)
			}
			count[s]++
			if has[s] == nil {
				has[s] = map[string]bool{}
			}
			paid[s] += cost(x.kind, x.seconds)
			for _, g := range x.groups {
				if !has[s][g] {
					has[s][g] = true
					paid[s] += cost(u.groups[g].kind, u.groups[g].seconds)
				}
			}
		}
		if n <= len(u.units) && slices.Contains(count, 0) {
			t.Errorf("of %d shards, one has none of %d units: %v", n, len(u.units), count)
		}
		for s := range n {
			if math.Abs(paid[s]-p.cost[s]) > 1e-6 {
				t.Errorf("of %d shards, shard %d costs %f by its units and groups, and the plan says %f", n, s+1, paid[s], p.cost[s])
			}
		}
		if again := carryPlan(u, n); !reflect.DeepEqual(again, p) {
			t.Errorf("of %d shards, two plans differ", n)
		}
	}
	r := &carryRun{i: 1, n: 3, units: u, shard: carryPlan(u, 3).shard}
	if r.here("TestCarryNone/part1") {
		t.Error("a unit that the file lacks is in shard 1")
	}
	if _, err := r.listed("TestCarryNone", false); err == nil {
		t.Error("a stop test that the file lacks isn't refused")
	}
	if _, err := r.listed("TestCarryMatrix/run9-none", true); err == nil {
		t.Error("a run of the matrix that the file lacks isn't refused under a shard")
	}
	for _, x := range []*carryRun{{units: u}, {none: true, units: u}, {weigh: true, units: u}} {
		_, err := x.listed("TestCarryNone", false)
		_, errMatrix := x.listed("TestCarryMatrix/run9-none", true)
		if (err == nil) != x.weigh || (errMatrix == nil) != !x.none {
			t.Errorf("%+v: a stop test that the file lacks is refused: %v, and a run of the matrix: %v", x, err, errMatrix)
		}
	}
	for parts := 1; parts <= 8; parts++ {
		in := make([]int, parts)
		for k := range 500 {
			p := stopPart(k, parts)
			if p < 0 || p >= parts || k > 0 && p != (stopPart(k-1, parts)+1)%parts {
				t.Fatalf("of %d parts, stop %d is in part %d", parts, k, p)
			}
			in[p]++
		}
		if slices.Min(in) < 500/parts {
			t.Errorf("of %d parts, the stops are %v", parts, in)
		}
	}
	for _, spec := range []string{"0/3", "4/3", "1/0", "3", "/3", "1/", "a/b", "1/2/3", "-1/2", " 1/2", "all"} {
		if _, _, _, err := carryShardSpec(spec); err == nil {
			t.Errorf("%q isn't refused", spec)
		}
	}
	for spec, want := range map[string][3]int{"": {0, 0, 0}, "none": {1, 0, 0}, "2/5": {0, 2, 5}} {
		none, i, n, err := carryShardSpec(spec)
		if got := [3]int{map[bool]int{true: 1}[none], i, n}; err != nil || got != want {
			t.Errorf("%q is %v, %v, want %v", spec, got, err, want)
		}
	}
}

// The units file's shard count is the rule's: the fewest shards whose
// costliest is within half of go test's 25 minutes, so a change to the units
// without weigh fails here.
func TestCarryShardCount(t *testing.T) {
	t.Parallel()
	u := carryUnitsNow(t)
	n, ok := carryShardCount(u)
	if !ok {
		logCostliest(t, u)
		t.Fatalf("no count of shards up to %d keeps the costliest within %d s on GitHub: split the costliest units, a stop test's into more parts", carryMostShards, carryShardMost)
	}
	if n != u.shards {
		t.Fatalf("assets/%s says shards %d, and its units take %d: run scripts/carry-shards.sh weigh on a Linux host", carryUnitsFile, u.shards, n)
	}
}

// logCostliest logs the ten units that cost most on GitHub, each with its
// groups, and the costliest shard at carryMostShards.
func logCostliest(t *testing.T, u *carryUnits) {
	t.Helper()
	cost := func(x carryUnit) float64 {
		c := x.seconds * carryFactor(x.kind)
		for _, g := range x.groups {
			c += u.groups[g].seconds * carryFactor(u.groups[g].kind)
		}
		return c
	}
	all := slices.Collect(maps.Values(u.units))
	slices.SortFunc(all, func(a, b carryUnit) int { return cmp.Or(cmp.Compare(cost(b), cost(a)), cmp.Compare(a.name, b.name)) })
	for _, x := range all[:min(10, len(all))] {
		t.Logf("%.0f s with its groups: %s %s %.2f %v", cost(x), x.name, x.kind, x.seconds, x.groups)
	}
	if len(all) > 0 {
		t.Logf("the costliest of %d shards: %.0f s", carryMostShards, slices.Max(carryPlan(u, carryMostShards).cost))
	}
}

// carryWeighFromEnv names gotestsum's JSON of an unsharded run of the stop
// units under carryWeighEnv, from which TestCarryWeigh writes carryUnitsFile.
const carryWeighFromEnv = "DEVVM_CARRY_WEIGH_FROM"

// TestCarryWeigh writes carryUnitsFile from carryWeighFromEnv's run, which
// scripts/carry-shards.sh weigh makes.
func TestCarryWeigh(t *testing.T) {
	from := os.Getenv(carryWeighFromEnv)
	if from == "" {
		skiptest.Skip(t, skiptest.OwnRun(carryWeighFromEnv), "scripts/carry-shards.sh weigh runs it, on the run it weighed")
	}
	b, err := os.ReadFile(from) //nolint:gosec // G304: the run that weigh names
	must(t, err)
	u, err := weighUnits(b)
	must(t, err)
	n, ok := carryShardCount(u)
	if !ok {
		logCostliest(t, u)
		t.Fatalf("no count of shards up to %d keeps the costliest within %d s on GitHub: split the costliest units, a stop test's into more parts", carryMostShards, carryShardMost)
	}
	u.shards = n
	logCostliest(t, u)
	must(t, os.WriteFile(carryUnitsFile, []byte(u.String()), 0o644)) //nolint:gosec // G306: a file of the repo's
	t.Logf("%d units in %d groups, in %d shards", len(u.units), len(u.groups), n)
}

// weighUnits is the units of a run of go test -json: each whole unit's
// seconds its own subtest's, each group's its harness line's, and a stop
// test's parts as many as keep each one's work about 1.5 times its group's,
// from 1 to 8, the test's own work shared among them.
func weighUnits(run []byte) (*carryUnits, error) {
	units := regexp.MustCompile(`carry-units: unit (\S+) (\S+)`)
	groups := regexp.MustCompile(`carry-units: group (\S+) (stop|collection) ([0-9.]+)`)
	elapsed, whole := map[string]float64{}, map[string]string{}
	u := &carryUnits{units: map[string]carryUnit{}, groups: map[string]carryGroup{}}
	for l := range strings.Lines(string(run)) {
		var e struct {
			Action, Test, Output string
			Elapsed              float64
		}
		if err := json.Unmarshal([]byte(l), &e); err != nil {
			return nil, fmt.Errorf("go test's JSON: %w: %q", err, l)
		}
		switch e.Action {
		case "pass":
			elapsed[e.Test] = e.Elapsed
		case "fail":
			if e.Test != "" {
				return nil, fmt.Errorf("%s failed: weigh only a run that passes", e.Test)
			}
		case "output":
			if m := units.FindStringSubmatch(e.Output); m != nil {
				whole[m[1]] = m[2]
			} else if m := groups.FindStringSubmatch(e.Output); m != nil {
				s, err := strconv.ParseFloat(m[3], 64)
				if err != nil {
					return nil, err
				}
				u.groups[m[1]] = carryGroup{kind: m[2], seconds: s}
			}
		}
	}
	// A test's time leaves out its parallel subtests, which run once it returns, as each of the matrix's cases
	// does: a unit's own work is the more of its own time and its subtests' together.
	below := map[string]float64{}
	for name, s := range elapsed {
		if i := strings.LastIndex(name, "/"); i > 0 {
			below[name[:i]] += s
		}
	}
	for name, kind := range whole {
		s, ok := elapsed[name]
		if !ok {
			return nil, fmt.Errorf("%s didn't pass", name)
		}
		u.units[name] = carryUnit{name: name, kind: kind, seconds: max(s, below[name])}
	}
	for g, x := range u.groups {
		if x.kind != unitStop {
			continue
		}
		own, ran := 0.0, 0
		for ; ; ran++ {
			s, ok := elapsed[fmt.Sprintf("%s/part%d", g, ran+1)]
			if !ok {
				break
			}
			own += s
		}
		if ran == 0 {
			return nil, fmt.Errorf("%s's parts didn't pass", g)
		}
		k := 8
		if x.seconds > 0 {
			k = min(max(int(math.Round(own/(1.5*x.seconds))), 1), 8)
		}
		for p := 1; p <= k; p++ {
			n := fmt.Sprintf("%s/part%d", g, p)
			u.units[n] = carryUnit{name: n, kind: unitStop, seconds: own / float64(k)}
		}
	}
	// As the file has them, so the count of shards that the file's seconds give is this one.
	hundredths := func(s float64) float64 { return math.Round(s*100) / 100 }
	for n, x := range u.units {
		for g := range u.groups {
			if strings.HasPrefix(n, g+"/") {
				x.groups = append(x.groups, g)
			}
		}
		slices.SortFunc(x.groups, func(a, b string) int { return cmp.Or(cmp.Compare(len(a), len(b)), cmp.Compare(a, b)) })
		x.seconds = hundredths(x.seconds)
		u.units[n] = x
	}
	for g, x := range u.groups {
		x.seconds = hundredths(x.seconds)
		u.groups[g] = x
	}
	return u, nil
}

// String is u as carryUnitsFile has it.
func (u *carryUnits) String() string {
	var b strings.Builder
	b.WriteString("# The stop units: what a carry shard runs whole, each with its own seconds in an unsharded run on 4 cores of a\n" +
		"# Linux host, and the groups a shard pays once for. Written by scripts/carry-shards.sh weigh.\n")
	fmt.Fprintf(&b, "shards %d\n# UNIT KIND SECONDS [GROUP…]\n", u.shards)
	for _, n := range slices.Sorted(maps.Keys(u.units)) {
		x := u.units[n]
		fmt.Fprintf(&b, "%s %s %.2f", n, x.kind, x.seconds)
		for _, g := range x.groups {
			b.WriteString(" " + g)
		}
		b.WriteString("\n")
	}
	for _, g := range slices.Sorted(maps.Keys(u.groups)) {
		fmt.Fprintf(&b, "group %s %s %.2f\n", g, u.groups[g].kind, u.groups[g].seconds)
	}
	return b.String()
}

// The units file reads as weigh writes it, and a line that isn't a unit's,
// a group's or the shard count, a second shard count or a unit's group
// without a line of its own are refused.
func TestCarryUnitsFile(t *testing.T) {
	t.Parallel()
	u := carryUnitsNow(t)
	if again, err := parseCarryUnits(u.String()); err != nil || !reflect.DeepEqual(again, u) {
		t.Errorf("the units file, written again, reads as %+v, %v", again, err)
	}
	for _, bad := range []string{
		"", "TestA stop 1\n", "shards 2\nshards 2\n", "shards 0\n", "shards 1\nTestA stop\n", "shards 1\nTestA wait 1\n",
		"shards 1\nTestA stop -1\n", "shards 1\nTestA stop 1\nTestA stop 1\n", "shards 1\nTestA stop 1 TestA\n",
		"shards 1\ngroup TestA case 1\n", "shards 1\ngroup TestA stop\n", "shards 1\ngroup TestA stop 1\ngroup TestA stop 1\n",
	} {
		if _, err := parseCarryUnits(bad); err == nil {
			t.Errorf("%q isn't refused", bad)
		}
	}
}
