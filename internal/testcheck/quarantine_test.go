package main

import (
	"strings"
	"testing"
)

// quarantineFiles are two packages, each with a TestA whose subtest "a.b"
// fails, and a TestB with one that does too.
func quarantineFiles() map[string]string {
	test := func(name string) string {
		return "\nfunc " + name + "(t *testing.T) {\n\tfor _, r := range []string{\"a.b\", \"axb\"} {\n" +
			"\t\tt.Run(r, func(t *testing.T) {\n\t\t\tif r == \"a.b\" {\n\t\t\t\tt.Error(\"flaked\")\n\t\t\t}\n\t\t})\n\t}\n}\n"
	}
	file := func(pkg string) string {
		return "package " + pkg + "\n\nimport \"testing\"\n" + test("TestA") + test("TestB")
	}
	return map[string]string{"a/a_test.go": file("a"), "b/b_test.go": file("b")}
}

// TestQuarantine checks that a package's quarantined tests alone are left
// out by the plan's -skip, under two parents at once, and that each one's
// own run is reported and fails nothing.
func TestQuarantine(t *testing.T) {
	f, _ := newModule(t, quarantineFiles())
	f.write(map[string]string{quarantineFile: "# why\na TestA/a.b real-clock #1 waits 2 s\na TestB/a.b retry the retry's fix\n"})
	var plan strings.Builder
	if err := quarantinePlan(t.Context(), f.env(), &plan); err != nil {
		t.Fatal(err)
	}
	fields := strings.Split(strings.TrimSpace(plan.String()), "\t")
	if len(fields) != 4 || fields[0] != "a" {
		t.Fatalf("the plan %q", plan.String())
	}
	rest, err := f.runJSON("-skip", fields[1], "./a")
	if err != nil {
		t.Errorf("the package without them: %v", err)
	}
	run, err := f.env().readRun([]string{rest})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"TestA/axb", "TestB/axb"} {
		if got := run.tests[testID{"a", name}].action; got != testPassed {
			t.Errorf("%s: %q, want it to run and pass", name, got)
		}
	}
	own, err := f.runJSON("-run", fields[2], "./a")
	if err == nil {
		t.Error("the quarantined test's own run passed")
	}
	var report strings.Builder
	if err := quarantineReport(f.env(), []string{own}, &report); err != nil {
		t.Errorf("the report: %v", err)
	}
	assertHolds(t, "the report", report.String(), "a.TestA/a.b: fail (real-clock, fixed by #1: waits 2 s)", "flaked", "a.TestB/a.b: didn't run to its end")
	if err := quarantineEmpty(f.env()); err == nil {
		t.Error("a release with a quarantined test: no error")
	} else {
		assertHolds(t, "the release", err.Error(), "a.TestA/a.b is quarantined until #1 lands")
	}
}

// TestQuarantineRefuses checks the lines that a quarantine can't have.
func TestQuarantineRefuses(t *testing.T) {
	f, _ := newModule(t, quarantineFiles())
	f.write(map[string]string{
		unitsFile:             "# units\nshards 2\nTestStop/later/part1 stop 1.5 TestStop/later\n",
		"assets/a_test.go":    goTest("assets", "TestStop", "TestOther"),
		"tests/e2e/e_test.go": "//go:build e2e\n\n" + goTest("e2e", "TestE2E", "TestHarnessA"),
	})
	for line, want := range map[string]string{
		"tests/e2e TestE2E retry #1 why":           "TestE2E is for real VMs",
		"tests/e2e TestHarnessA retry #1 why":      "",
		"a TestA real-clock #1":                    "PACKAGE TEST CLASS FIX WHY",
		"a TestA slow #1 why":                      "slow isn't a class",
		"a TestGone retry #1 why":                  "a has no test TestGone",
		"assets TestStop retry #1 why":             "stop unit TestStop/later/part1",
		"assets TestStop/later/part1 retry #1 x":   "stop unit TestStop/later/part1",
		"assets TestStop/later/part1/x retry #1 x": "stop unit TestStop/later/part1",
		"assets TestOther retry #1 why":            "",
		"# a comment":                              "",
	} {
		f.write(map[string]string{quarantineFile: line + "\n"})
		err := quarantinePlan(t.Context(), f.env(), &strings.Builder{})
		switch {
		case want == "" && err != nil:
			t.Errorf("%q: %v", line, err)
		case want != "" && err == nil:
			t.Errorf("%q: no error, want %q", line, want)
		case want != "":
			assertHolds(t, line, err.Error(), want)
		}
	}
}
