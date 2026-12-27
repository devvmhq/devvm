package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/devvmhq/devvm/internal/skiptest"
	"github.com/devvmhq/devvm/internal/testcheck/testnames"
)

// skipsFile lists every skip that a run may report.
const skipsFile = "testdata/skips.txt"

// scriptTest is the test whose subtests are the CLI tests' scripts, and
// cliDir its package.
const (
	scriptTest = "TestScript"
	cliDir     = "internal/cli"
)

// skipLine is one line of skipsFile: the tests of one package that may skip
// for one condition, and why.
type skipLine struct {
	n    int // its line number
	dir  string
	test string // a test's name, or a glob whose * is any characters
	cond skiptest.Cond
}

// parseSkips reads skipsFile's text: PACKAGE TEST CONDITION REASON a line,
// in order, with # starting a comment line.
func parseSkips(text string) ([]skipLine, error) {
	var lines []skipLine
	var errs []error
	last := ""
	for i, l := range strings.Split(text, "\n") {
		f := strings.Fields(l)
		if len(f) == 0 || strings.HasPrefix(f[0], "#") {
			continue
		}
		if len(f) < 4 {
			errs = append(errs, fmt.Errorf("%s:%d: a line is PACKAGE TEST CONDITION REASON", skipsFile, i+1))
			continue
		}
		c, err := skiptest.Parse(f[2])
		if err != nil {
			errs = append(errs, fmt.Errorf("%s:%d: %w", skipsFile, i+1, err))
		}
		key := strings.Join(f[:3], " ")
		if key <= last {
			errs = append(errs, fmt.Errorf("%s:%d: %s comes before %s, or is there twice", skipsFile, i+1, key, last))
		}
		last = key
		lines = append(lines, skipLine{i + 1, f[0], f[1], c})
	}
	return lines, errors.Join(errs...)
}

// takes reports whether l lists the test id's skip for c, whose parts may
// be in another order.
func (l skipLine) takes(id testID, c skiptest.Cond) bool {
	pattern := strings.ReplaceAll(regexp.QuoteMeta(l.test), `\*`, ".*")
	ok, err := regexp.MatchString("^"+pattern+"$", id.name)
	return err == nil && ok && l.dir == id.dir &&
		slices.Equal(slices.Sorted(slices.Values(l.cond.Parts())), slices.Sorted(slices.Values(c.Parts())))
}

// gone is why l can match no test of a tree with funcs and scripts, or "".
func (l skipLine) gone(funcs map[testID]testnames.Targets, scripts []string) string {
	name, sub, _ := strings.Cut(l.test, "/")
	_, there := funcs[testID{l.dir, name}]
	switch {
	case !slices.ContainsFunc(slices.Collect(maps.Keys(funcs)), func(id testID) bool { return id.dir == l.dir }):
		return "no tests are in " + l.dir
	case strings.Contains(name, "*"):
		return ""
	case !there:
		return l.dir + " has no test " + name
	case l.dir == cliDir && name == scriptTest && sub != "" && !strings.Contains(sub, "*") && !slices.Contains(scripts, sub):
		return "there's no script " + sub
	}
	return ""
}

// skipOf is the condition and the reason of a skip, from the line of its
// output that says why (skipOutput).
var (
	markedSkip = regexp.MustCompile(regexp.QuoteMeta(skiptest.Marker) + `(\S+): (.*)$`)
	scriptSkip = regexp.MustCompile(`^> ((?:\[[^]]*\]\s*)*)skip\s*(.*)$`)
)

// skipOf reads them, an error for a skip with no condition.
func skipOf(o outcome) (skiptest.Cond, string, error) {
	if m := markedSkip.FindStringSubmatch(o.skipLine); m != nil {
		c, err := skiptest.Parse(m[1])
		return c, m[2], err
	}
	if m := scriptSkip.FindStringSubmatch(o.skipLine); m != nil {
		c, err := skiptest.FromScript(strings.TrimSpace(m[1]))
		reason := strings.Trim(m[2], "'")
		if reason == "" {
			reason = "it runs what isn't there"
		}
		return c, reason, err
	}
	return skiptest.Cond{}, "", errors.New("it says no condition: a test skips through skiptest.Skip alone")
}

// skips holds the whole run in the go test -json files to skipsFile: each
// skip must match a line, each line's test must still be there, and each
// test that builds here must have run (notRun). It prints every skip with
// its condition, and on GitHub adds them to the run's summary.
func skips(ctx context.Context, e env, files []string, out io.Writer) error {
	text, err := os.ReadFile(filepath.Join(e.Dir, skipsFile))
	if err != nil {
		return err
	}
	lines, err := parseSkips(string(text))
	if err != nil {
		return err
	}
	run, err := e.readRun(files)
	if err != nil {
		return err
	}
	quarantined, err := readQuarantine(e)
	if err != nil {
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
	rows, errs := skipRows(run, lines)
	errs = append(errs, goneSkips(lines, funcs, testnames.Scripts(tree))...)
	errs = append(errs, notRun(run, funcs, quarantined, e.GOOS+"/"+e.GOARCH)...)
	report := fmt.Sprintf("## Skipped tests on %s: %d\n\n| Package | Test | Condition | Why |\n| --- | --- | --- | --- |\n%s\n", e.GOOS, len(rows), strings.Join(rows, "\n"))
	if _, err := io.WriteString(out, report); err != nil {
		return err
	}
	if e.Summary != "" {
		if err := appendFile(e.Summary, report); err != nil {
			return err
		}
	}
	return errors.Join(errs...)
}

// skipRows is a table's row for each skip of run, and an error for each
// that no line lists or that says no condition.
func skipRows(run testRun, lines []skipLine) (rows []string, errs []error) {
	for _, id := range run.sorted() {
		o := run.tests[id]
		if o.action != testSkipped {
			continue
		}
		c, reason, err := skipOf(o)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s skipped, and %w", id, err))
			continue
		}
		if !slices.ContainsFunc(lines, func(l skipLine) bool { return l.takes(id, c) }) {
			errs = append(errs, fmt.Errorf("%s skipped as %s, which %s doesn't list. If it may, add the line:\n%s", id, c, skipsFile, proposed(id, c, reason)))
		}
		rows = append(rows, fmt.Sprintf("| %s | %s | %s | %s |", id.dir, cell(id.name), c, cell(reason)))
	}
	return rows, errs
}

// shownNames is how many of a package's tests that didn't run are named.
const shownNames = 5

// notRun is an error for each package with test functions that build for
// target and have no outcome in run: its folder isn't one that go list
// ./... has, or its run ended before them. It leaves out the end-to-end
// tests on real VMs, the quarantined tests, and the examples, as go runs
// only those that say what they print.
func notRun(run testRun, funcs map[testID]testnames.Targets, quarantined quarantineList, target string) []error {
	missing := map[string][]string{}
	for _, id := range slices.SortedFunc(maps.Keys(funcs), compareIDs) {
		if finished(run.tests[id].action) || !slices.Contains(funcs[id], target) || !needsNoVM(id) ||
			quarantined.covers(id) || strings.HasPrefix(id.name, "Example") {
			continue
		}
		missing[id.dir] = append(missing[id.dir], id.name)
	}
	var errs []error
	for _, dir := range slices.Sorted(maps.Keys(missing)) {
		names := missing[dir]
		shown := strings.Join(names[:min(len(names), shownNames)], ", ")
		if more := len(names) - shownNames; more > 0 {
			shown += fmt.Sprintf(" and %d more", more)
		}
		errs = append(errs, fmt.Errorf("%s has tests that build for %s and didn't run to their end: %s. Either go list ./... leaves the package out, or its run ended before them", dir, target, shown))
	}
	return errs
}

// cell is s as a table's cell.
func cell(s string) string { return strings.ReplaceAll(s, "|", `\|`) }

// proposed is the line of skipsFile for a skip.
func proposed(id testID, c skiptest.Cond, reason string) string {
	return id.dir + " " + id.name + " " + c.String() + " " + reason
}

// goneSkips is an error for each line whose test isn't one of a tree's
// funcs and scripts.
func goneSkips(lines []skipLine, funcs map[testID]testnames.Targets, scripts []string) []error {
	var errs []error
	for _, l := range lines {
		if why := l.gone(funcs, scripts); why != "" {
			errs = append(errs, fmt.Errorf("%s:%d: %s: take the line out", skipsFile, l.n, why))
		}
	}
	return errs
}

// funcSet is tree's test, fuzz and example functions, with the targets that
// each is built for.
func funcSet(tree testnames.Tree) (map[testID]testnames.Targets, error) {
	funcs, err := testnames.Funcs(tree)
	if err != nil {
		return nil, err
	}
	set := map[testID]testnames.Targets{}
	for f, targets := range funcs {
		set[testID{f.Dir, f.Name}] = targets
	}
	return set, nil
}

// appendFile adds text to the end of the file name.
func appendFile(name, text string) error {
	f, err := os.OpenFile(name, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600) //nolint:gosec // GitHub's own file for the run
	if err != nil {
		return err
	}
	_, err = f.WriteString(text)
	return errors.Join(err, f.Close())
}
