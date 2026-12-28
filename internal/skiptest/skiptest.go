// Package skiptest is a test's one way to skip (Skip): for a condition of a
// fixed set, such as another OS or a tool that isn't there, which it checks
// itself when it can, so a test that skips where its condition doesn't hold
// fails instead. Each skip's message names its condition, which the skip
// report (internal/testcheck) holds to testdata/skips.txt, so a test that
// stops running on a host shows by name.
//
// It's for tests only, and standard library only, so internal/proxy's tests
// use it too.
package skiptest

import (
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
)

// Marker begins every skip's message, "skiptest: COND: REASON", which the
// skip report reads.
const Marker = "skiptest: "

// Skip skips t for c, the condition that holds here, after checking each
// part of c that it can tell itself; when one doesn't hold, it fails t
// instead, naming it. reason says what the test needs that c takes away.
func Skip(t testing.TB, c Cond, reason string) {
	t.Helper()
	hostOf().skip(t, c, reason)
}

// NeedTool is the path of the program name on PATH. With none, it skips t.
func NeedTool(t testing.TB, name string) string {
	t.Helper()
	p, err := exec.LookPath(name)
	if err != nil {
		Skip(t, NoTool(name), "it runs "+name)
	}
	return p
}

// host is what the conditions are checked against. hostOf fills it from
// this process, and a test with a host of its own.
type host struct {
	goos, goarch string
	uid          int
	cgo, short   bool
	hasTool      func(name string) bool
	getenv       func(name string) string
}

// hostOf is this process's host.
func hostOf() host {
	return host{
		goos: runtime.GOOS, goarch: runtime.GOARCH, uid: os.Geteuid(), cgo: cgoBuilt, short: testing.Short(),
		hasTool: func(name string) bool {
			_, err := exec.LookPath(name)
			return err == nil
		},
		getenv: os.Getenv,
	}
}

// skip is Skip on h.
func (h host) skip(t testing.TB, c Cond, reason string) {
	t.Helper()
	switch {
	case len(c.parts) == 0:
		t.Fatal("skiptest: a skip with no condition")
	case strings.TrimSpace(reason) == "" || strings.Contains(reason, "\n"):
		t.Fatalf("skiptest: a skip's reason is one line that says what the test needs, not %q", reason)
	}
	for _, p := range c.parts {
		if err := p.check(); err != nil {
			t.Fatalf("skiptest: %v", err)
		}
		if !p.holds(h) {
			t.Fatalf("skiptest: it skips as %s (%s), and %s doesn't hold here: skip for what the test really needs", c, reason, p)
		}
	}
	t.Skip(Marker + c.String() + ": " + reason)
}
