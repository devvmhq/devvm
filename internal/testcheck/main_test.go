package main

import (
	"errors"
	"io"
	"strings"
	"syscall"
	"testing"
)

// TestRun checks each command as scripts/test.sh runs it, over one run of a
// module's tests: a branch that removes a subtest and says so, whose test
// that changed runs again.
func TestRun(t *testing.T) {
	defer syscall.Umask(syscall.Umask(0o022)) // the stress run changes this process's
	f, base := newModule(t, map[string]string{"a/a_test.go": rows("", "", "a", "b"), skipsFile: "# none\n"})
	f.write(since("one\n"))
	f.commit("the checks' start", nil)
	head := f.commit("fewer rows\n\nRemoved-tests: a.TestRows/b why\n", map[string]string{"a/a_test.go": rows("", "", "a")})
	report := f.mainRun()
	e := f.env()
	e.StressTmp = t.TempDir()
	e.TestBase = base
	for _, tc := range []struct {
		args []string
		want string // what it prints
	}{
		{[]string{"base"}, base + "\n"},
		{[]string{"base", "--since", checksSince}, base + "\n"},
		{[]string{"skips", report}, "## Skipped tests on linux: 0"},
		{[]string{"seeds", report}, "Each package's order"},
		{[]string{"removed", base}, ""},
		{[]string{"messages", base}, ""},
		{[]string{"due", "subtests"}, ""},
		{[]string{"due", "stress"}, ""},
		{[]string{"subtests", base, report}, "the subtests of 1 tests can have changed"},
		{[]string{"stress", base, report}, "./a, runs of each: 10: TestRows"},
		{[]string{"stress", head, report}, "of the 0 tests"},
		{[]string{"quarantine", "plan"}, ""},
		{[]string{"quarantine", "report", report}, ""},
		{[]string{"quarantine", "empty"}, ""},
	} {
		var out strings.Builder
		if err := run(t.Context(), e, tc.args, &out, io.Discard); err != nil {
			t.Errorf("%v: %v\n%s", tc.args, err, out.String())
		}
		if tc.want == "" && out.String() != "" || !strings.Contains(out.String(), tc.want) {
			t.Errorf("%v printed %q, want %q", tc.args, out.String(), tc.want)
		}
	}
}

// TestRunUsage checks the command lines that testcheck doesn't take.
func TestRunUsage(t *testing.T) {
	f, _ := newModule(t, nil)
	for _, line := range []string{
		"nope", "base x", "base --since", "changed", "skips", "seeds", "removed", "removed a b", "messages", "subtests a", "stress a",
		"due", "due skips", "quarantine", "quarantine nope", "quarantine plan x", "quarantine report", "quarantine empty x",
	} {
		if err := run(t.Context(), f.env(), strings.Fields(line), io.Discard, io.Discard); !errors.Is(err, errUsage) {
			t.Errorf("testcheck %s: %v, want its usage", line, err)
		}
	}
}

// TestRunFails checks that a command fails on a base that's no commit and on
// a run's file that isn't there, rather than passing with nothing checked.
func TestRunFails(t *testing.T) {
	f, base := newModule(t, map[string]string{"a/a_test.go": rows("", "", "a", "b"), skipsFile: "# none\n"})
	f.commit("fewer", map[string]string{"a/a_test.go": rows("", "", "a")})
	for _, line := range []string{
		"base", "changed nope", "skips gone", "seeds gone", "removed nope", "subtests nope gone", "subtests " + base + " gone",
		"stress nope gone", "stress " + base + " gone", "quarantine report gone",
	} {
		if err := run(t.Context(), f.env(), strings.Fields(line), io.Discard, io.Discard); err == nil || errors.Is(err, errUsage) {
			t.Errorf("testcheck %s: %v, want what went wrong", line, err)
		}
	}
}
