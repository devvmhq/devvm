package main

import (
	"strings"
	"testing"

	"github.com/devvmhq/devvm/internal/testcheck/testnames"
)

// reachFiles are a package's tests: TestDirect calls helper, TestTable
// reads a table that calls deep, TestMethod calls a method, TestExternal,
// of the external tests, calls what export_test.go exports, and TestNone
// uses nothing.
func reachFiles() map[string]string {
	return map[string]string{
		"a/a_test.go": `package a

import "testing"

// helper is a comment.
func helper(t *testing.T) { t.Helper() }

func deep() int { return 1 }

var table = []int{deep(), 2}

type fix struct{ n int }

func (f fix) check(t *testing.T) { t.Log(f.n) }

func (f fix) other(t *testing.T) { t.Log(f.n) }

func TestDirect(t *testing.T) { helper(t) }

func TestTable(t *testing.T) { t.Log(table) }

func TestMethod(t *testing.T) { fix{1}.check(t) }

func TestNone(t *testing.T) { helper := 1; t.Log(helper) }
`,
		"a/export_test.go":        "package a\n\nfunc Exported() int { return 1 }\n",
		"a/x_test.go":             "package a_test\n\nimport (\n\t\"testing\"\n\n\t\"example.com/m/a\"\n)\n\nfunc TestExternal(t *testing.T) { t.Log(a.Exported()) }\n",
		"a/a_windows_test.go":     "package a\n\nimport \"testing\"\n\nfunc TestWindows(t *testing.T) { helper(t) }\n",
		"b/b_test.go":             "package b\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\nfunc setup() {}\n\nfunc TestMain(m *testing.M) { setup(); os.Exit(m.Run()) }\n\nfunc TestB(t *testing.T) {}\n",
		"c/c_test.go":             "package c\n\nimport \"testing\"\n\nfunc init() {}\n\nfunc TestC(t *testing.T) {}\n",
		"d/init_test.go":          "package d\n\nfunc init() {}\n",
		"d/d_test.go":             goTest("d", "TestD"),
		"testdata/script/x.txtar": "",
	}
}

// touchedBy is the tests that putting now in place of old in the file p of
// reachFiles touches, those whose own code changed with a *.
func touchedBy(t *testing.T, p, old, now string) string {
	t.Helper()
	before, after := testnames.Tree{}, testnames.Tree{}
	for name, text := range reachFiles() {
		before[name], after[name] = text, text
	}
	if !strings.Contains(before[p], old) {
		t.Fatalf("%s has no %q", p, old)
	}
	after[p] = strings.Replace(before[p], old, now, 1)
	changed, err := changedTests(before, after, [2]string{"linux", "amd64"})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, c := range changed {
		name := c.name
		if c.own {
			name += "*"
		}
		names = append(names, name)
	}
	return strings.Join(names, " ")
}

// TestChangedTests checks which tests a change touches: those whose code it
// is, and those that reach it, never the package's others.
func TestChangedTests(t *testing.T) {
	for _, tc := range []struct{ name, file, old, new, want string }{
		{"a test", "a/a_test.go", "t.Log(table)", "t.Log(table, 1)", "TestTable*"},
		{"a new test", "a/a_test.go", "func deep", "func TestNew(t *testing.T) {}\n\nfunc deep", "TestNew*"},
		{"a helper", "a/a_test.go", "t.Helper()", "t.Helper(); t.Log()", "TestDirect"},
		{"a helper through a table", "a/a_test.go", "return 1", "return 3", "TestTable"},
		{"a table's row", "a/a_test.go", ", 2}", "}", "TestTable"},
		{"a method", "a/a_test.go", "check(t *testing.T) { t.Log(f.n) }", "check(t *testing.T) { t.Log() }", "TestMethod"},
		{"a method nothing calls", "a/a_test.go", "other(t *testing.T) { t.Log(f.n) }", "other(t *testing.T) { t.Log() }", ""},
		{"an external test's helper", "a/export_test.go", "return 1", "return 2", "TestExternal"},
		{"a comment", "a/a_test.go", "// helper is a comment.", "// helper is\n// another.\n", ""},
		{"spacing", "a/a_test.go", "func deep() int { return 1 }", "func deep() int {\n\n\treturn 1\n}", ""},
		{"another OS's", "a/a_windows_test.go", "helper(t)", "helper(t); t.Log()", ""},
		{"what TestMain calls", "b/b_test.go", "func setup() {}", "func setup() { _ = 1 }", "TestB"},
		{"TestMain gone", "b/b_test.go", "func TestMain(m *testing.M) { setup(); os.Exit(m.Run()) }", "", "TestB"},
		{"a new init", "b/b_test.go", "func setup() {}", "func setup() {}\n\nfunc init() {}", "TestB"},
		{"an init's change", "c/c_test.go", "func init() {}", "func init() { _ = 1 }", "TestC"},
		{"an init's file that nothing builds", "d/init_test.go", "package d", "//go:build never\n\npackage d", "TestD"},
		{"an init gone", "c/c_test.go", "func init() {}", "", "TestC"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := touchedBy(t, tc.file, tc.old, tc.new); got != tc.want {
				t.Errorf("%q, want %q", got, tc.want)
			}
		})
	}
}

// TestChangedConstants checks that a change to a group of constants, whose
// values can come from their places in it, changes each of them.
func TestChangedConstants(t *testing.T) {
	file := func(names string) map[string]string {
		return map[string]string{"a/a_test.go": "package a\n\nimport \"testing\"\n\nconst (\n\t" + names + "\n)\n\nfunc TestA(t *testing.T) { t.Log(two) }\n"}
	}
	got, err := changedTests(file("zero = iota\n\ttwo"), file("zero = iota\n\tone\n\ttwo"), [2]string{"linux", "amd64"})
	if err != nil || len(got) != 1 || got[0].own {
		t.Errorf("%v, %v; want TestA alone, which reaches the change", got, err)
	}
}
