package main

import (
	"bufio"
	"bytes"
	"encoding/json"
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
)

// testID is a test of a run: its package's folder from the repository's
// root, and its name as go test prints it, a subtest's included.
type testID struct{ dir, name string }

func (id testID) String() string { return id.dir + "." + id.name }

// root is the top-level test that id is, or is a subtest of.
func (id testID) root() testID {
	name, _, _ := strings.Cut(id.name, "/")
	return testID{id.dir, name}
}

// compareIDs sorts by folder, then name.
func compareIDs(a, b testID) int {
	return strings.Compare(a.dir+"\x00"+a.name, b.dir+"\x00"+b.name)
}

// The outcomes of a test that ended, as go test -json names them.
const (
	testPassed  = "pass"
	testFailed  = "fail"
	testSkipped = "skip"
)

// finished reports whether action is one of them.
func finished(action string) bool {
	return action == testPassed || action == testFailed || action == testSkipped
}

// outcome is how a test of a run ended.
type outcome struct {
	action  string  // testPassed, testFailed or testSkipped, "" for one that didn't end
	elapsed float64 // in seconds
	// skipLine is the last line of the test's output that says why it
	// skipped: skiptest's message, or a script's skip.
	skipLine string
}

// testRun is what one or more runs' go test -json files hold.
type testRun struct {
	tests map[testID]outcome
	// seeds are the packages' shuffle seeds, by folder.
	seeds map[string]string
}

// event is a line of go test -json.
type event struct {
	Action  string
	Package string
	Test    string
	Output  string
	Elapsed float64
}

// skipOutput is a line of a test's output that says why it skips: a
// skiptest message after its file and line, or a script's skip as
// testscript logs each command it runs.
var skipOutput = regexp.MustCompile(`^\s+(?:\S+\.go:\d+: ` + regexp.QuoteMeta(skiptest.Marker) + `|> (?:\[[^]]*\]\s*)*skip\b)`)

// shuffled is the line that a shuffled test binary prints first.
var shuffled = regexp.MustCompile(`^-test\.shuffle (\d+)\n?$`)

// readRun reads the go test -json files into one run. A test that ran in
// more than one is as it ended last. A line that isn't JSON, which go's
// tools print beside it, is left out, but one that starts as JSON and
// doesn't parse fails, as a file cut short would hide what follows.
func (e env) readRun(files []string) (testRun, error) {
	module, err := modulePath(e)
	if err != nil {
		return testRun{}, err
	}
	r := testRun{map[testID]outcome{}, map[string]string{}}
	for _, name := range files {
		f, err := os.Open(name) //nolint:gosec // the run's own report
		if err != nil {
			return testRun{}, err
		}
		err = eachEvent(f, func(e event) { r.add(module, e) })
		_ = f.Close() // only read
		if err != nil {
			return testRun{}, fmt.Errorf("%s: %w", name, err)
		}
	}
	return r, nil
}

// eachEvent calls f with each event of a go test -json stream.
func eachEvent(from io.Reader, f func(event)) error {
	in := bufio.NewReader(from)
	for n := 1; ; n++ {
		line, err := in.ReadBytes('\n')
		if bytes.HasPrefix(line, []byte("{")) {
			var e event
			if err := json.Unmarshal(line, &e); err != nil {
				return fmt.Errorf("line %d: %w", n, err)
			}
			f(e)
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// add takes in one event.
func (r testRun) add(module string, e event) {
	dir := dirOf(module, e.Package)
	if e.Test == "" {
		if m := shuffled.FindStringSubmatch(e.Output); m != nil {
			r.seeds[dir] = m[1]
		}
		return
	}
	id := testID{dir, e.Test}
	o := r.tests[id]
	switch {
	case e.Action == "run":
		o = outcome{}
	case e.Action == "output" && skipOutput.MatchString(e.Output):
		o.skipLine = strings.TrimSpace(e.Output)
	case finished(e.Action):
		o.action, o.elapsed = e.Action, e.Elapsed
	}
	r.tests[id] = o
}

// sorted is the run's tests, in order.
func (r testRun) sorted() []testID {
	ids := make([]testID, 0, len(r.tests))
	for id := range r.tests {
		ids = append(ids, id)
	}
	slices.SortFunc(ids, compareIDs)
	return ids
}

// dirOf is the folder, from the module's root, of the package at pkg.
func dirOf(module, pkg string) string {
	if pkg == module {
		return "."
	}
	return strings.TrimPrefix(pkg, module+"/")
}

// modulePath is the path that e's go.mod names.
func modulePath(e env) (string, error) {
	text, err := os.ReadFile(filepath.Join(e.Dir, "go.mod"))
	if err != nil {
		return "", err
	}
	for line := range strings.Lines(string(text)) {
		if f := strings.Fields(line); len(f) == 2 && f[0] == "module" {
			return f[1], nil
		}
	}
	return "", errors.New("go.mod has no module line")
}

// seeds prints each package's shuffle seed, for running a failure's order
// again.
func seeds(e env, files []string, out io.Writer) error {
	r, err := e.readRun(files)
	if err != nil {
		return err
	}
	var b strings.Builder
	b.WriteString("Each package's order in this run, to run it again with go test and the run's flags:\n")
	for _, dir := range slices.Sorted(maps.Keys(r.seeds)) {
		fmt.Fprintf(&b, "  ./%s -shuffle=%s\n", dir, r.seeds[dir])
	}
	_, err = io.WriteString(out, b.String())
	return err
}
