package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

const (
	// quarantineFile lists the tests that flaked, each until its fix lands.
	quarantineFile = "testdata/quarantine.txt"
	// unitsFile lists the carry's stop units, one a line after its count.
	unitsFile = "assets/testdata/carry-units.txt"
)

// flakeClasses are what makes a test flake.
func flakeClasses() []string {
	return []string{
		"reused-pids", "real-clock", "host-config", "unique-values", "fs-order", "umask-locale",
		"tool-path", "kernel-config", "randomness", "test-order", "upstream-network", "retry",
	}
}

// quarantineLine is one quarantined test.
type quarantineLine struct {
	n int // its line number
	testID
	class, fix, why string
}

// quarantineList is quarantineFile's lines.
type quarantineList []quarantineLine

// readQuarantine reads quarantineFile, refusing a line that isn't PACKAGE
// TEST CLASS FIX WHY, a class that isn't one, and a carry's stop unit, as
// scripts/carry-shards.sh needs every unit to run where it's planned.
func readQuarantine(e env) (quarantineList, error) {
	text, err := os.ReadFile(filepath.Join(e.Dir, quarantineFile))
	if err != nil {
		return nil, err
	}
	var list quarantineList
	var errs []error
	for i, l := range strings.Split(string(text), "\n") {
		f := strings.Fields(l)
		switch {
		case len(f) == 0 || strings.HasPrefix(f[0], "#"):
			continue
		case len(f) < 5:
			errs = append(errs, fmt.Errorf("%s:%d: a line is PACKAGE TEST CLASS FIX WHY", quarantineFile, i+1))
			continue
		case !slices.Contains(flakeClasses(), f[2]):
			errs = append(errs, fmt.Errorf("%s:%d: %s isn't a class: %s", quarantineFile, i+1, f[2], strings.Join(flakeClasses(), ", ")))
		}
		list = append(list, quarantineLine{i + 1, testID{f[0], f[1]}, f[2], f[3], strings.Join(f[4:], " ")})
	}
	if !slices.ContainsFunc(list, func(l quarantineLine) bool { return l.dir == assetsDir }) {
		return list, errors.Join(errs...)
	}
	units, err := os.ReadFile(filepath.Join(e.Dir, unitsFile))
	if err != nil {
		return nil, err
	}
	for _, l := range list {
		if unit := stopUnit(string(units), l.name); l.dir == assetsDir && unit != "" {
			errs = append(errs, fmt.Errorf("%s:%d: %s is or holds the carry's stop unit %s, which runs in the shard it's planned in: fix it instead", quarantineFile, l.n, l.name, unit))
		}
	}
	return list, errors.Join(errs...)
}

// stopUnit is the unit of the units file's text that the test name is,
// holds or is part of, or "".
func stopUnit(units, name string) string {
	for line := range strings.Lines(units) {
		unit, _, _ := strings.Cut(line, " ")
		if strings.HasPrefix(unit, "Test") && (strings.HasPrefix(unit+"/", name+"/") || strings.HasPrefix(name, unit+"/")) {
			return unit
		}
	}
	return ""
}

// holds reports whether the top-level test id is quarantined, or has a
// subtest that is, so no check runs it again.
func (q quarantineList) holds(id testID) bool {
	return slices.ContainsFunc(q, func(l quarantineLine) bool { return l.root() == id })
}

// covers reports whether the test id is quarantined, by a line of its own or
// of a test above it.
func (q quarantineList) covers(id testID) bool {
	return slices.ContainsFunc(q, func(l quarantineLine) bool {
		return l.dir == id.dir && strings.HasPrefix(id.name+"/", l.name+"/")
	})
}

// pattern is a -run or -skip pattern for the test name alone, and what's
// below it.
func pattern(name string) string {
	levels := strings.Split(name, "/")
	for i, l := range levels {
		levels[i] = "^" + regexp.QuoteMeta(l) + "$"
	}
	return strings.Join(levels, "/")
}

// quarantinePlan prints, for each package with a quarantined test, its
// folder, a -skip pattern of all of them, and a -run pattern of each, a tab
// between: scripts/test.sh runs the package without them, and then each on
// its own. A line whose test is gone fails.
func quarantinePlan(ctx context.Context, e env, out io.Writer) error {
	list, err := readQuarantine(e)
	if err != nil || len(list) == 0 {
		return err
	}
	tree, err := workingTree(ctx, e)
	if err != nil {
		return err
	}
	funcs, err := funcSet(tree)
	if err != nil {
		return err
	}
	var errs []error
	var dirs []string
	patterns := map[string][]string{}
	for _, l := range list {
		if _, there := funcs[l.root()]; !there {
			errs = append(errs, fmt.Errorf("%s:%d: %s has no test %s: take the line out", quarantineFile, l.n, l.dir, l.root().name))
		}
		if l.dir == e2eDir && !runsHere(l.root()) {
			errs = append(errs, fmt.Errorf("%s:%d: %s is for real VMs, and mise run test runs none", quarantineFile, l.n, l.name))
		}
		if !slices.Contains(dirs, l.dir) {
			dirs = append(dirs, l.dir)
		}
		patterns[l.dir] = append(patterns[l.dir], pattern(l.name))
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	for _, dir := range dirs {
		if _, err := fmt.Fprintf(out, "%s\t%s\t%s\n", dir, strings.Join(patterns[dir], "|"), strings.Join(patterns[dir], "\t")); err != nil {
			return err
		}
	}
	return nil
}

// shownLines is how many of a quarantined test's last lines its report
// shows when it failed.
const shownLines = 20

// quarantineReport prints how each quarantined test did in the go test
// -json files of its own runs. It fails nothing: that's what a quarantine
// is.
func quarantineReport(e env, files []string, out io.Writer) error {
	list, err := readQuarantine(e)
	if err != nil {
		return err
	}
	module, err := modulePath(e)
	if err != nil {
		return err
	}
	run, err := e.readRun(files)
	if err != nil {
		return err
	}
	var b strings.Builder
	for _, l := range list {
		how := run.tests[l.testID].action
		if how == "" {
			how = "didn't run to its end"
		}
		fmt.Fprintf(&b, "quarantined: %s: %s (%s, fixed by %s: %s)\n", l.testID, how, l.class, l.fix, l.why)
		if how == testPassed || how == testSkipped {
			continue
		}
		lines, err := outputOf(module, l.testID, files)
		if err != nil {
			return err
		}
		for _, line := range lines[max(0, len(lines)-shownLines):] {
			b.WriteString("  " + line)
		}
	}
	_, err = io.WriteString(out, b.String())
	return err
}

// outputOf is what the test id and its subtests printed in files, a line
// each.
func outputOf(module string, id testID, files []string) ([]string, error) {
	var lines []string
	for _, name := range files {
		f, err := os.Open(name) //nolint:gosec // the run's own report
		if err != nil {
			return nil, err
		}
		err = eachEvent(f, func(e event) {
			if e.Output != "" && dirOf(module, e.Package) == id.dir && strings.HasPrefix(e.Test+"/", id.name+"/") {
				lines = append(lines, e.Output)
			}
		})
		_ = f.Close() // only read
		if err != nil {
			return nil, err
		}
	}
	return lines, nil
}

// quarantineEmpty fails while a test is quarantined, naming each, as a
// release waits for them.
func quarantineEmpty(e env) error {
	list, err := readQuarantine(e)
	if err != nil {
		return err
	}
	var errs []error
	for _, l := range list {
		errs = append(errs, fmt.Errorf("%s is quarantined until %s lands (%s): a release waits for it", l.testID, l.fix, l.why))
	}
	return errors.Join(errs...)
}
