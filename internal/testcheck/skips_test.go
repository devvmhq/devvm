package main

import (
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// events writes go test -json lines to a file and returns it.
func events(t *testing.T, lines ...string) string {
	t.Helper()
	name := filepath.Join(t.TempDir(), "run.json")
	if err := os.WriteFile(name, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return name
}

// skipEvents are the events of a test, as FOLDER:NAME, that prints output
// and skips.
func skipEvents(test, output string) []string {
	dir, name, _ := strings.Cut(test, ":")
	of := `"Package":"example.com/m/` + dir + `","Test":"` + name + `"`
	return []string{
		`{"Action":"run",` + of + `}`,
		`{"Action":"output",` + of + `,"Output":"` + output + `\n"}`,
		`{"Action":"skip",` + of + `,"Elapsed":0}`,
	}
}

// endEvents are the events of tests, each as FOLDER:NAME, that end with
// action, or that start and don't end for none.
func endEvents(action string, tests ...string) []string {
	var lines []string
	for _, test := range tests {
		dir, name, _ := strings.Cut(test, ":")
		of := `"Package":"example.com/m/` + dir + `","Test":"` + name + `"}`
		lines = append(lines, `{"Action":"run",`+of)
		if action != "" {
			lines = append(lines, `{"Action":"`+action+`",`+of)
		}
	}
	return lines
}

// TestNotRun checks that each test that builds here must have ended in the
// run, whatever its outcome, and which needn't: another OS's, TestE2E, a
// quarantined one and an example.
func TestNotRun(t *testing.T) {
	src := func(pkg string, names ...string) string {
		text := "package " + pkg + "\nimport \"testing\"\n"
		for _, name := range names {
			text += "func " + name + "(t *testing.T) {}\n"
		}
		return text
	}
	files := map[string]string{
		"a/a_test.go":         src("a", "TestA", "FuzzA", "TestSlow") + "func ExampleA() {}\n",
		"a/a_darwin_test.go":  src("a", "TestMac"),
		"b/b_test.go":         src("b", "TestB1", "TestB2", "TestB3", "TestB4", "TestB5", "TestB6", "TestB7"),
		"tests/e2e/e_test.go": "//go:build e2e\n\n" + src("e2e", "TestE2E", "TestHarnessE"),
		skipsFile:             "# none\n",
		quarantineFile:        "a TestSlow real-clock nobody it waits\n",
	}
	b := []string{"b:TestB1", "b:TestB2", "b:TestB3", "b:TestB4", "b:TestB5", "b:TestB6", "b:TestB7"}
	all := slices.Concat(endEvents(testPassed, "a:TestA", "tests/e2e:TestHarnessE"), endEvents(testFailed, "a:FuzzA"), endEvents(testPassed, b...))
	for _, tc := range []struct {
		name, goos string
		lines      []string
		want       []string // what the error holds, none for no error
	}{
		{name: "a whole run", lines: all},
		{name: "a package left out", lines: all[:6], want: []string{"b has tests that build for linux/amd64", "TestB1, TestB2, TestB3, TestB4, TestB5 and 2 more"}},
		{name: "a test that didn't end", lines: append(slices.Clone(all), endEvents("", "a:TestA")...), want: []string{"a has tests that build", "to their end: TestA. "}},
		{name: "the harness's left out", lines: all[4:], want: []string{"a has tests", "to their end: TestA. "}},
		{name: "another OS's", goos: "darwin", lines: all, want: []string{"build for darwin/amd64", "to their end: TestMac. "}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := newModule(t, nil)
			f.write(files)
			e := f.env()
			if tc.goos != "" {
				e.GOOS = tc.goos
			}
			err := skips(t.Context(), e, []string{events(t, tc.lines...)}, io.Discard)
			if len(tc.want) == 0 {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil {
				t.Fatal("no error")
			}
			assertHolds(t, "the error", err.Error(), tc.want...)
		})
	}
}

// TestSkips checks what the skip report refuses: a skip that no line
// lists, one that says no condition, and a line whose test is gone; and
// what it takes: a skip that a line, or a glob's, lists, a script's by its
// own condition, and a line that no test of the run skipped for.
func TestSkips(t *testing.T) {
	const marked = `    a_test.go:9: skiptest: `
	files := map[string]string{
		"a/a_test.go":                 "package a\nimport \"testing\"\nfunc TestA(t *testing.T) {}\nfunc TestB(t *testing.T) {}\n",
		"internal/cli/s_test.go":      "package cli\nimport \"testing\"\nfunc TestScript(t *testing.T) {}\n",
		"testdata/script/clone.txtar": "[!exec:jq] skip\n",
	}
	ran := endEvents(testPassed, "a:TestA", "a:TestB", "internal/cli:TestScript")
	for _, tc := range []struct {
		name, list string
		skips      []string
		want       []string // what the error holds, none for no error
	}{
		{name: "listed", list: "a TestA os:!linux,root why", skips: skipEvents("a:TestA", marked+"root,os:!linux: a reason")},
		{name: "a glob", list: "a TestA/* no-tool:jq why", skips: skipEvents("a:TestA/x/y", marked+"no-tool:jq: a reason")},
		{name: "every test", list: "a * no-tool:jq why", skips: skipEvents("a:TestB", marked+"no-tool:jq: a reason")},
		{name: "any tool", list: "a * no-tool:* why", want: []string{`"*" isn't a value`}},
		{name: "one condition more", list: "a * no-tool:jq why", skips: skipEvents("a:TestB", marked+"no-tool:jq,os:!linux: a reason"), want: []string{"a.TestB skipped as no-tool:jq,os:!linux"}},
		{name: "none skipped", list: "a TestA root why"},
		{
			name: "a script", list: "internal/cli TestScript/clone no-tool:jq why",
			skips: skipEvents("internal/cli:TestScript/clone", "        > [!exec:jq] skip"),
		},
		{
			name: "not listed", list: "a TestA no-tool:jq why", skips: skipEvents("a:TestA", marked+"root: a reason"),
			want: []string{"a.TestA skipped as root", "add the line:\na TestA root a reason"},
		},
		{name: "a glob of another test", list: "a TestA/* root why", skips: skipEvents("a:TestA", marked+"root: a reason"), want: []string{"a.TestA skipped as root"}},
		{name: "another package's", list: "internal/cli * root why", skips: skipEvents("a:TestA", marked+"root: a reason"), want: []string{"a.TestA skipped as root"}},
		{name: "a bare skip", skips: skipEvents("a:TestA", "    a_test.go:9: root"), want: []string{"a.TestA skipped, and it says no condition"}},
		{
			name: "a script's skip for no listed kind", skips: skipEvents("internal/cli:TestScript/clone", "        > [net] skip 'x'"),
			want: []string{"TestScript/clone skipped, and [net]"},
		},
		{name: "a test gone", list: "a TestC root why", want: []string{"testdata/skips.txt:1: a has no test TestC"}},
		{name: "a package gone", list: "b * root why", want: []string{"no tests are in b"}},
		{name: "a script gone", list: "internal/cli TestScript/gone root why", want: []string{"there's no script gone"}},
		{name: "a short line", list: "a TestA root", want: []string{"PACKAGE TEST CONDITION REASON"}},
		{name: "a condition that isn't one", list: "a TestA nope why", want: []string{`"nope" isn't a condition`}},
		{name: "out of order", list: "a TestB root why\na TestA root why", want: []string{"testdata/skips.txt:2: a TestA root comes before a TestB root"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := newModule(t, files)
			f.write(map[string]string{skipsFile: tc.list + "\n"})
			e := f.env()
			e.Summary = filepath.Join(t.TempDir(), "summary")
			var out strings.Builder
			err := skips(t.Context(), e, []string{events(t, slices.Concat(ran, tc.skips, []string{"not JSON"})...)}, &out)
			if len(tc.want) == 0 {
				if err != nil {
					t.Fatal(err)
				}
				summary, err := os.ReadFile(e.Summary)
				if err != nil || string(summary) != out.String() {
					t.Errorf("the summary %q, %v; want what it printed, %q", summary, err, out.String())
				}
				return
			}
			if err == nil {
				t.Fatal("no error")
			}
			assertHolds(t, "the error", err.Error(), tc.want...)
		})
	}
}

// TestReadRunCut checks that a file cut short fails, as it hides what
// follows.
func TestReadRunCut(t *testing.T) {
	f, _ := newModule(t, nil)
	if _, err := f.env().readRun([]string{events(t, `{"Action":"run","Pack`)}); err == nil {
		t.Error("no error")
	}
}

// TestSeeds checks that each package's seed is printed.
func TestSeeds(t *testing.T) {
	f, _ := newModule(t, nil)
	var out strings.Builder
	err := seeds(f.env(), []string{events(t, `{"Action":"output","Package":"example.com/m/a","Output":"-test.shuffle 42\n"}`)}, &out)
	if err != nil {
		t.Fatal(err)
	}
	assertHolds(t, "seeds", out.String(), "  ./a -shuffle=42\n")
}
