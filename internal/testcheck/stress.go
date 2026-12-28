package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// How often the stress run runs a test: one whose own code changed, and one
// that reaches a change, as each CLI script that changed does.
const (
	ownCount   = 10
	reachCount = 3
)

const (
	// stressBudget is the most seconds of tests, by the main run's times,
	// that a stress run plans, but for one run of each changed test.
	stressBudget = 15 * 60
	// leastElapsed is what a quicker test counts as, in seconds, and a test
	// whose every run together takes cheapCost at most keeps them all.
	leastElapsed = 0.1
	cheapCost    = 2
	// stressRuns is how many packages the stress run runs at once: each
	// runs its own tests in parallel.
	stressRuns = 4
)

// stressed is one test, or one CLI script, that the stress run runs.
type stressed struct {
	testID
	own     bool // its own code changed, so it always runs
	count   int
	elapsed float64
}

// stressPlan is what the stress run runs for the range from base, given the
// main run: each test that the range touches (changedTests), and each CLI
// script it changed, but the quarantined, and what fitting the budget did,
// a line each.
func stressPlan(ctx context.Context, e env, base string, main testRun) ([]stressed, []string, error) {
	before, err := treeAt(ctx, e, base)
	if err != nil {
		return nil, nil, err
	}
	after, err := workingTree(ctx, e)
	if err != nil {
		return nil, nil, err
	}
	changed, err := changedTests(before, after, [2]string{e.GOOS, e.GOARCH})
	if err != nil {
		return nil, nil, err
	}
	quarantined, err := readQuarantine(e)
	if err != nil {
		return nil, nil, err
	}
	var plan []stressed
	add := func(id testID, own bool, count int) {
		plan = append(plan, stressed{id, own, count, max(leastElapsed, main.tests[id].elapsed)})
	}
	for _, c := range changed {
		switch {
		case !runsHere(c.testID) || quarantined.holds(c.testID):
		case c.own:
			add(c.testID, true, ownCount)
		default:
			add(c.testID, false, reachCount)
		}
	}
	for _, p := range slices.Sorted(maps.Keys(after)) {
		script := testID{cliDir, scriptTest + "/" + strings.TrimSuffix(path.Base(p), path.Ext(p))}
		old, there := before[p]
		if changed := !there || old != after[p]; changed && !strings.HasSuffix(p, ".go") && !quarantined.covers(script) {
			add(script, true, reachCount)
		}
	}
	fitted, notes := fit(plan)
	return fitted, notes, nil
}

// fit holds plan to the budget: it lowers the costliest test's count, one
// run at a time, down to one each, then drops the costliest of those that
// only reach a change. A changed test always keeps one run, and a cheap one
// all of its. notes says what it lowered and dropped.
func fit(plan []stressed) (fitted []stressed, notes []string) {
	was := map[testID]int{}
	cheap := map[testID]bool{}
	total := 0.0
	cost := func(s stressed) float64 { return s.elapsed * float64(s.count) }
	for _, s := range plan {
		was[s.testID] = s.count
		cheap[s.testID] = cost(s) <= cheapCost
		total += cost(s)
	}
	costliest := func(may func(stressed) bool) int {
		at := -1
		for i, s := range plan {
			if !cheap[s.testID] && may(s) && (at < 0 || cost(s) > cost(plan[at])) {
				at = i
			}
		}
		return at
	}
	fitted = plan
	for total > stressBudget {
		if i := costliest(func(s stressed) bool { return s.count > 1 }); i >= 0 {
			plan[i].count--
			total -= plan[i].elapsed
			continue
		}
		i := costliest(func(s stressed) bool { return !s.own && s.count > 0 })
		if i < 0 {
			break
		}
		plan[i].count = 0
		total -= plan[i].elapsed
	}
	lowered := 0
	for _, s := range plan {
		switch {
		case s.count == 0:
			notes = append(notes, fmt.Sprintf("%s reaches a change, and is left out to keep to %d minutes", s.testID, stressBudget/60))
		case s.count < was[s.testID]:
			lowered++
		}
	}
	if lowered > 0 {
		notes = append(notes, fmt.Sprintf("tests run fewer than %d or %d times to keep to %d minutes: %d", ownCount, reachCount, stressBudget/60, lowered))
	}
	fitted = slices.DeleteFunc(fitted, func(s stressed) bool { return s.count == 0 })
	return fitted, notes
}

// stressCall is one go test of the stress run: tests of one package that
// run as often.
type stressCall struct {
	dir     string
	scripts bool
	count   int
	names   []string
	elapsed float64
}

// stressCalls groups plan into go test calls, in order.
func stressCalls(plan []stressed) []stressCall {
	type key struct {
		dir     string
		scripts bool
		count   int
	}
	var order []key
	calls := map[key]stressCall{}
	for _, s := range plan {
		name, isScript := strings.CutPrefix(s.name, scriptTest+"/")
		k := key{s.dir, isScript, s.count}
		c, ok := calls[k]
		if !ok {
			order = append(order, k)
			c = stressCall{dir: s.dir, scripts: isScript, count: s.count}
		}
		c.names = append(c.names, name)
		c.elapsed += s.elapsed * float64(s.count)
		calls[k] = c
	}
	out := make([]stressCall, len(order))
	for i, k := range order {
		out[i] = calls[k]
	}
	return out
}

// args are go test's arguments for c, but its package. Its time limit is
// far past what the main run's times say it takes, so only a hang meets it.
func (c stressCall) args() []string {
	run := exactly(c.names)
	if c.scripts {
		run = pattern(scriptTest) + "/" + run
	}
	limit := 20*time.Minute + time.Duration(3*c.elapsed)*time.Second
	return append(packageFlags(c.dir), "-count="+strconv.Itoa(c.count), "-timeout="+limit.String(), "-run", run)
}

// stressZone is the stress run's time zone: half an hour of daylight saving,
// south of the equator, so no host of ours is in it.
const stressZone = "Australia/Lord_Howe"

// stress runs the tests that the range from base touches again, more than
// once, in a shuffled order, and in an environment that no host has by
// default: umask 002, another locale and time zone, and temporary files on
// another file system (DEVVM_STRESS_TMPDIR). files are the main run's go
// test -json files, whose times it plans from. It changes this process's
// umask, which its children inherit.
func stress(ctx context.Context, e env, base string, files []string, out io.Writer) (err error) {
	main, err := e.readRun(files)
	if err != nil {
		return err
	}
	plan, notes, err := stressPlan(ctx, e, base, main)
	if err != nil {
		return err
	}
	calls := stressCalls(plan)
	var b strings.Builder
	fmt.Fprintf(&b, "the stress run, of the %d tests that the changes since %s touch:\n", len(plan), base)
	for _, c := range calls {
		fmt.Fprintf(&b, "  ./%s, runs of each: %d: %s\n", c.dir, c.count, strings.Join(c.names, " "))
	}
	for _, n := range notes {
		b.WriteString("  " + n + "\n")
	}
	if e.StressTmp == "" {
		b.WriteString("  DEVVM_STRESS_TMPDIR isn't set, so its temporary files are on the main run's file system\n")
	}
	if _, err := io.WriteString(out, b.String()); err != nil || len(calls) == 0 {
		return err
	}
	if e.StressTmp != "" {
		if err := os.MkdirAll(e.StressTmp, 0o700); err != nil {
			return err
		}
	}
	tmp, err := os.MkdirTemp(e.StressTmp, "stress.")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(tmp)) }()
	syscall.Umask(0o002)
	// t.TempDir takes GOTMPDIR over TMPDIR.
	environ := []string{"LC_ALL=C.UTF-8", "TZ=" + stressZone, "TMPDIR=" + tmp, "GOTMPDIR=" + tmp}
	return runStress(ctx, e, calls, environ, out)
}

// runStress runs calls, a package's one after another and stressRuns
// packages at once, and prints each one's output once it ends.
func runStress(ctx context.Context, e env, calls []stressCall, environ []string, out io.Writer) error {
	byDir := map[string][]stressCall{}
	for _, c := range calls {
		byDir[c.dir] = append(byDir[c.dir], c)
	}
	var mu sync.Mutex // guards out and errs
	var errs []error
	var wg sync.WaitGroup
	slots := make(chan struct{}, stressRuns)
	for _, dir := range slices.Sorted(maps.Keys(byDir)) {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			for _, c := range byDir[dir] {
				var printed bytes.Buffer
				args := append(c.args(), "-shuffle=on", "./"+dir)
				runErr := e.GoTest(ctx, e.Dir, environ, &printed, args...)
				mu.Lock()
				_, err := out.Write(printed.Bytes())
				errs = append(errs, err)
				if runErr != nil {
					errs = append(errs, stressFailure(c, printed.Bytes(), environ, runErr))
				}
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

// stressFailure says how to run a failed call again, its order from what it
// printed.
func stressFailure(c stressCall, printed []byte, environ []string, runErr error) error {
	order := "on"
	for line := range bytes.Lines(printed) {
		if m := shuffled.FindSubmatch(line); m != nil {
			order = string(m[1])
		}
	}
	args := c.args()
	args[len(args)-1] = "'" + args[len(args)-1] + "'"
	var vars []string
	for _, v := range environ {
		// The run's own folder is gone by then, and the one it was in stays.
		if name, value, _ := strings.Cut(v, "="); strings.HasSuffix(name, "TMPDIR") {
			v = name + "=" + filepath.Dir(value)
		}
		vars = append(vars, v)
	}
	return fmt.Errorf("the stress run of ./%s failed: %w. Run it again with:\n(umask 002; %s go test %s -shuffle=%s ./%s)",
		c.dir, runErr, strings.Join(vars, " "), strings.Join(args, " "), order, c.dir)
}
