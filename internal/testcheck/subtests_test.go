package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// rows is a test file of package a whose TestRows has a subtest for each
// row, after setup, with more tests after it.
func rows(setup, more string, rows ...string) string {
	return "package a\n\nimport \"testing\"\n\nfunc TestRows(t *testing.T) {\n\t" + setup + "\n\tfor _, r := range []string{\"" + strings.Join(rows, `", "`) + "\"} {\n" +
		"\t\tt.Run(r, func(t *testing.T) {})\n\t}\n}\n" + more
}

// runSubtests runs the check on the fixture as it stands, after its own
// tests, and returns what it printed.
func runSubtests(t *testing.T, f *fixture, base string) (string, error) {
	t.Helper()
	var out strings.Builder
	err := subtests(t.Context(), f.env(), base, []string{f.mainRun()}, &out)
	if left := f.git("worktree", "list", "--porcelain"); strings.Count(left, "worktree ") != 1 {
		t.Errorf("a worktree is left:\n%s", left)
	}
	return out.String(), err
}

// TestSubtests checks that a table's row that's gone or renamed fails,
// naming its subtest, and passes once a commit names it; and that one whose
// test skips here, or didn't get to it at the base, isn't taken for gone.
func TestSubtests(t *testing.T) {
	const random = "\nfunc TestTemp(t *testing.T) { t.Run(t.TempDir(), func(t *testing.T) {}) }\n"
	for _, tc := range []struct {
		name          string
		before, after string
		want          []string // what the error holds, none for no error
		said          string   // what it prints
	}{
		{name: "a row gone", before: rows("", "", "a", "b b"), after: rows("", "", "a"), want: []string{"\nRemoved-tests: a.TestRows/b_b WHY"}},
		{name: "a row renamed", before: rows("", "", "a", "b"), after: rows("", "", "a", "c"), want: []string{"\nRemoved-tests: a.TestRows/b WHY"}},
		{name: "a row with a slash", before: rows("", "", "a", "c/d"), after: rows("", "", "a"), want: []string{"\nRemoved-tests: a.TestRows/c/d WHY"}},
		{name: "a row added", before: rows("", "", "a"), after: rows("", "", "a", "b")},
		{name: "the test skips now", before: rows("", "", "a", "b"), after: rows(`t.Skip("skiptest: root: x")`, "", "a")},
		{name: "the base's test fails", before: rows(`t.Fatal("x")`, "", "a", "b"), after: rows("", "", "a"), said: "at the base, a.TestRows: fail"},
		{name: "the base doesn't build", before: rows("undefined()", "", "a", "b"), after: rows("", "", "a"), said: "didn't build"},
		{
			name: "a name no code gives", before: rows("", random, "a"), after: rows("t.Log()", strings.Replace(random, "{ t.Run", "{ t.Log(); t.Run", 1), "a"),
			want: []string{"a.TestTemp/", "ran in only one of two runs of the same code"},
		},
		{name: "a test nothing changed", before: rows("", random, "a"), after: rows("", random, "a"), said: "no test's subtests can have changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, base := newModule(t, map[string]string{"a/a_test.go": tc.before})
			f.commit("change it", map[string]string{"a/a_test.go": tc.after})
			out, err := runSubtests(t, f, base)
			assertHolds(t, "it printed", out, tc.said)
			if (err == nil) != (len(tc.want) == 0) {
				t.Fatalf("%v, want %q\n%s", err, tc.want, out)
			}
			if err == nil {
				return
			}
			assertHolds(t, "the error", err.Error(), tc.want...)
			if strings.Contains(tc.want[0], removedKey) {
				f.commit("name it\n\n"+strings.TrimSpace(strings.Replace(tc.want[0], "WHY", "it's gone", 1)), nil)
				if _, err := runSubtests(t, f, base); err != nil {
					t.Errorf("once it's named: %v", err)
				}
			}
		})
	}
}

// TestSubtestsPending checks that a pending line names a subtest whose
// removal isn't committed, and not one whose removal is, whatever else isn't.
func TestSubtestsPending(t *testing.T) {
	f, base := newModule(t, map[string]string{"a/a_test.go": rows("", "", "a", "b"), "b/b_test.go": goTest("b", "TestB")})
	if err := os.WriteFile(pendingName(t.Context(), f.env()), []byte("Removed-tests: a.TestRows/b why\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.write(map[string]string{"a/a_test.go": rows("", "", "a")})
	if out, err := runSubtests(t, f, base); err != nil {
		t.Errorf("not committed: %v\n%s", err, out)
	}
	f.commit("no line", nil)
	f.write(map[string]string{"b/b_test.go": goTest("b", "TestB", "TestMore")})
	if _, err := runSubtests(t, f, base); err == nil {
		t.Error("committed without its line, beside a change that isn't: no error")
	}
}

// TestSubtestsJudged checks that a test of the same name in another package
// that runs again, a quarantined one here, isn't judged with it.
func TestSubtestsJudged(t *testing.T) {
	inB := func(text string) string { return strings.Replace(text, "package a", "package b", 1) }
	f, base := newModule(t, map[string]string{
		"a/a_test.go": rows("", "", "a", "b"),
		"b/b_test.go": inB(rows("", "\nfunc TestOther(t *testing.T) {}\n", "a", "b")),
	})
	f.commit("change both", map[string]string{
		quarantineFile: "b TestRows/b retry #1 why\n",
		"a/a_test.go":  rows("t.Log()", "", "a", "b"),
		"b/b_test.go":  inB(rows("", "\nfunc TestOther(t *testing.T) { t.Log() }\n", "a", "b")),
	})
	run, err := f.runJSON("-skip", pattern("TestRows/b"), "./b")
	if err != nil {
		t.Fatal(err)
	}
	other, err := f.runJSON("./a")
	if err != nil {
		t.Fatal(err)
	}
	if err := subtests(t.Context(), f.env(), base, []string{run, other}, &strings.Builder{}); err != nil {
		t.Error(err)
	}
}

// TestSubtestRoots checks which tests run again for what changed beside
// their code: every one of a package whose testdata changed, that reads a
// folder of the root's testdata, or whose subtests a helper package makes;
// never a CLI script's, a quarantined test's, nor one of tests/e2e's on
// VMs; and off Linux, only the tests that no Linux build has.
func TestSubtestRoots(t *testing.T) {
	files := map[string]string{
		"a/a_test.go":             goTest("a", "TestA", "TestA2"),
		"b/b_test.go":             goTest("b", "TestB") + "\nconst golden = \"../testdata/golden/x\"\n",
		"c/c_test.go":             "package c\n\nimport (\n\t\"testing\"\n\n\t_ \"example.com/m/internal/ctest\"\n)\n\nfunc TestC(t *testing.T) {}\n",
		"internal/ctest/c.go":     "package ctest\n\nimport \"testing\"\n\nfunc Rows(t *testing.T) { t.Run(\"a\", nil) }\n",
		"internal/ctest/plain.go": "package ctest\n\nfunc Plain() {}\n",
		"internal/cli/s_test.go":  goTest("cli", scriptTest, "TestOther"),
		"e/e_test.go":             goTest("e", "TestE") + "\nvar states = []string{\"..\", \"testdata\", \"states\"}\n",
		"testdata/states/x":       "1",
		"d/d_test.go":             goTest("d", "TestHere"),
		"d/d_darwin_test.go":      goTest("d", "TestMac"),
		"tests/e2e/e_test.go":     "//go:build e2e\n\n" + goTest("e2e", "TestE2E", "TestHarnessA"),
		"testdata/golden/x":       "1",
		"testdata/script/x.txtar": "1",
		"internal/cli/testdata/x": "1",
		"a/testdata/deep/x":       "1",
		"tests/e2e/testdata/x":    "1",
		"d/testdata/x":            "1",
	}
	for _, tc := range []struct{ name, change, gone, goos, quarantine, want string }{
		{name: "the root's testdata, joined", change: "testdata/states/x", want: "e.TestE"},
		{name: "a helper's file gone", change: "go.sum", gone: "internal/ctest/c.go", want: "c.TestC"},
		{name: "its testdata", change: "a/testdata/deep/x", want: "a.TestA a.TestA2"},
		{name: "the root's testdata", change: "testdata/golden/x", want: "b.TestB"},
		{name: "a helper that makes subtests", change: "internal/ctest/c.go", want: "c.TestC"},
		{name: "a helper that doesn't", change: "internal/ctest/plain.go"},
		{name: "a script", change: "testdata/script/x.txtar"},
		{name: "the scripts' package", change: "internal/cli/testdata/x", want: "internal/cli.TestOther"},
		{name: "the end-to-end tests", change: "tests/e2e/testdata/x", want: "tests/e2e.TestHarnessA"},
		{name: "a quarantined test", change: "a/testdata/deep/x", quarantine: "a TestA/x retry #1 why\n", want: "a.TestA2"},
		{name: "on Linux", change: "d/testdata/x", want: "d.TestHere"},
		{name: "on macOS", change: "d/testdata/x", goos: "darwin", want: "d.TestMac"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, base := newModule(t, files)
			f.write(map[string]string{tc.change: files[tc.change] + "\n", quarantineFile: tc.quarantine})
			if tc.gone != "" {
				if err := os.Remove(filepath.Join(f.dir, tc.gone)); err != nil {
					t.Fatal(err)
				}
			}
			e := f.env()
			if tc.goos != "" {
				e.GOOS = tc.goos
			}
			roots, err := subtestRoots(t.Context(), e, base)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, r := range roots {
				got = append(got, r.String())
			}
			if g := strings.Join(got, " "); g != tc.want {
				t.Errorf("%q, want %q", g, tc.want)
			}
		})
	}
}

// TestGoTestEnv checks that a run of the checks' own gets no file of the
// carry's names, which would change what CI holds the main run to, nor the
// CLI tests' coverage, and what it's given.
func TestGoTestEnv(t *testing.T) {
	names := filepath.Join(t.TempDir(), "names")
	t.Setenv("DEVVM_CARRY_SHARD_NAMES", names)
	t.Setenv("CLI_GOCOVERDIR", names)
	f, _ := newModule(t, map[string]string{"a/a_test.go": `package a

import (
	"os"
	"testing"
)

func TestEnv(t *testing.T) {
	if os.Getenv("DEVVM_CARRY_SHARD_NAMES")+os.Getenv("CLI_GOCOVERDIR") != "" || os.Getenv("DEVVM_CARRY_SHARD") != "none" || os.Getenv("GIVEN") != "1" {
		t.Error(os.Environ())
	}
}
`})
	var out strings.Builder
	if err := goTestIn(t.Context(), f.dir, []string{"GIVEN=1"}, &out, "-count=1", "./a"); err != nil {
		t.Errorf("%v\n%s", err, out.String())
	}
	if _, err := os.Stat(names); !os.IsNotExist(err) {
		t.Errorf("the names file: %v", err)
	}
}
