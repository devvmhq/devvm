package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/devvmhq/devvm/internal/leaktest"
)

// planned is a plan as text: each test and its count.
func planned(plan []stressed) string {
	parts := make([]string, len(plan))
	for i, s := range plan {
		parts[i] = fmt.Sprintf("%s x%d", s.testID, s.count)
	}
	return strings.Join(parts, ", ")
}

// TestStressPlan checks what the stress run runs for a change, and how
// often.
func TestStressPlan(t *testing.T) {
	helped := "package a\n\nimport \"testing\"\n\nfunc help() { %s }\n\nfunc TestA(t *testing.T) { help() }\n\nfunc TestB(t *testing.T) { help() }\n\nfunc TestC(t *testing.T) {}\n"
	files := map[string]string{
		"a/a_test.go":             fmt.Sprintf(helped, ""),
		"internal/cli/s_test.go":  goTest("cli", scriptTest, "TestOther"),
		"testdata/script/x.txtar": "1",
		"testdata/script/y.txtar": "1",
		"tests/e2e/e_test.go":     "//go:build e2e\n\n" + goTest("e2e", "TestE2E", "TestHarnessA"),
	}
	for _, tc := range []struct{ name, file, text, quarantine, want string }{
		{name: "a changed test", file: "a/a_test.go", text: strings.Replace(files["a/a_test.go"], "TestC(t *testing.T) {", "TestC(t *testing.T) { t.Log()", 1), want: "a.TestC x10"},
		{name: "a changed helper", file: "a/a_test.go", text: fmt.Sprintf(helped, "_ = 1"), want: "a.TestA x3, a.TestB x3"},
		{name: "a comment", file: "a/a_test.go", text: files["a/a_test.go"] + "// more\n"},
		{name: "a script", file: "testdata/script/x.txtar", text: "2", want: "internal/cli.TestScript/x x3"},
		{name: "a new script", file: "testdata/script/z.txtar", want: "internal/cli.TestScript/z x3"},
		{name: "the scripts' test", file: "internal/cli/s_test.go", text: strings.ReplaceAll(files["internal/cli/s_test.go"], "{}", "{ t.Log() }"), want: "internal/cli.TestOther x10"},
		{name: "the end-to-end tests", file: "tests/e2e/e_test.go", text: strings.ReplaceAll(files["tests/e2e/e_test.go"], "{}", "{ t.Log() }"), want: "tests/e2e.TestHarnessA x10"},
		{name: "a quarantined test", file: "a/a_test.go", text: fmt.Sprintf(helped, "_ = 1"), quarantine: "a TestA/x retry #1 why\n", want: "a.TestB x3"},
		{name: "a quarantined script", file: "testdata/script/x.txtar", text: "2", quarantine: "internal/cli TestScript/x retry #1 why\n"},
		{name: "a script beside a quarantined one", file: "testdata/script/x.txtar", text: "2", quarantine: "internal/cli TestScript/y retry #1 why\n", want: "internal/cli.TestScript/x x3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, base := newModule(t, files)
			f.write(map[string]string{tc.file: tc.text, quarantineFile: tc.quarantine})
			plan, notes, err := stressPlan(t.Context(), f.env(), base, testRun{})
			if err != nil || planned(plan) != tc.want || len(notes) > 0 {
				t.Errorf("%s, %v, %v; want %s", planned(plan), notes, err, tc.want)
			}
		})
	}
}

// TestStressFits checks how a plan is held to the budget: the costliest
// test's count goes down first, none below one, then those that only reach
// a change go, a changed test always stays, and a cheap one keeps its count.
func TestStressFits(t *testing.T) {
	test := func(name string, own bool, count int, elapsed float64) stressed {
		return stressed{testID{"a", name}, own, count, elapsed}
	}
	for _, tc := range []struct {
		name  string
		plan  []stressed
		want  string
		notes int
	}{
		{"within it", []stressed{test("A", true, 10, 60), test("B", false, 3, 60)}, "a.A x10, a.B x3", 0},
		{"the costliest lowered", []stressed{test("A", true, 10, 100), test("B", false, 3, 60)}, "a.A x7, a.B x3", 1},
		{"one dropped", []stressed{test("A", true, 10, 500), test("B", false, 3, 300), test("C", false, 3, 350)}, "a.A x1, a.B x1", 2},
		{"a cheap one beside it", []stressed{test("A", true, 10, 2000), test("B", true, 10, 0.2), test("C", false, 3, 0.1)}, "a.A x1, a.B x10, a.C x3", 1},
		{"a changed test alone past it", []stressed{test("A", true, 10, 2000), test("B", false, 3, 1)}, "a.A x1", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, notes := fit(tc.plan)
			if planned(got) != tc.want || len(notes) != tc.notes {
				t.Errorf("%s, notes %q; want %s and %d notes", planned(got), notes, tc.want, tc.notes)
			}
		})
	}
}

// TestStressCalls checks the go test commands: a package's tests of one
// count together, assets without the race detector, tests/e2e with its tag,
// and the scripts below TestScript.
func TestStressCalls(t *testing.T) {
	calls := stressCalls([]stressed{
		{testID{"a", "TestA"}, true, 10, 60},
		{testID{"a", "TestB"}, false, 3, 1},
		{testID{"a", "TestC"}, true, 10, 60},
		{testID{assetsDir, "TestD"}, true, 10, 1},
		{testID{e2eDir, "TestHarnessE"}, true, 10, 1},
		{testID{cliDir, "TestScript/x.y"}, true, 3, 1},
	})
	var got []string
	for _, c := range calls {
		got = append(got, c.dir+": "+strings.Join(c.args(), " "))
	}
	want := []string{
		"a: -race -count=10 -timeout=1h20m0s -run ^(TestA|TestC)$",
		"a: -race -count=3 -timeout=20m9s -run ^(TestB)$",
		"assets: -count=10 -timeout=20m30s -run ^(TestD)$",
		"tests/e2e: -race -tags e2e -count=10 -timeout=20m30s -run ^(TestHarnessE)$",
		`internal/cli: -race -count=3 -timeout=20m9s -run ^TestScript$/^(x\.y)$`,
	}
	if !slices.Equal(got, want) {
		t.Errorf("%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// stressChild is set for TestStressFindsUmask's child, which is this test
// binary run as testcheck itself, as a umask is the whole process's.
const stressChild = "TESTCHECK_STRESS_CHILD"

// TestMain runs testcheck instead of the tests in TestStressFindsUmask's
// child.
func TestMain(m *testing.M) {
	if os.Getenv(stressChild) != "" {
		main()
	}
	leaktest.Main(m)
}

// TestStressFindsUmask checks the stress run whole: a test that takes its
// umask to be 022 passes in the main run, and fails in the stress run, which
// names it, its order and its environment.
func TestStressFindsUmask(t *testing.T) {
	f, base := newModule(t, map[string]string{"a/a_test.go": goTest("a", "TestMode")})
	f.write(map[string]string{"a/a_test.go": `package a

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMode(t *testing.T) {
	p := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(p, nil, 0o666); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(p); err != nil || fi.Mode() != 0o644 {
		t.Errorf("%v, %v, in %s, %s, %s", fi.Mode(), err, os.Getenv("TZ"), os.Getenv("LC_ALL"), p)
	}
}
`})
	old := syscall.Umask(0o022)
	defer syscall.Umask(old)
	run := f.mainRun()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	tmp := filepath.Join(t.TempDir(), "other")
	cmd := exec.CommandContext(t.Context(), self, "stress", base, run) //nolint:gosec // this test binary
	cmd.Dir = f.dir
	cmd.Env = append(without(os.Environ(), "GITHUB_", "DEVVM_TEST_"), stressChild+"=1", "DEVVM_STRESS_TMPDIR="+tmp)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err = cmd.Run()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 1 {
		t.Fatalf("%v, want it to fail\n%s\n%s", err, stdout.String(), stderr.String())
	}
	assertHolds(t, "its output", stdout.String(), "./a, runs of each: 10: TestMode", "--- FAIL: TestMode", "-rw-rw-r--", stressZone+", C.UTF-8, "+tmp)
	assertHolds(t, "its error", stderr.String(), "the stress run of ./a failed", "umask 002", "-run '^(TestMode)$' -shuffle=")
	if strings.Contains(stderr.String(), "-shuffle=on") {
		t.Errorf("its error has no seed: %s", stderr.String())
	}
	if left, err := os.ReadDir(tmp); err != nil || len(left) > 0 {
		t.Errorf("left in its temporary folder: %v, %v", left, err)
	}
}

// TestStressWhere checks where the subtests check and the stress run run:
// the table in Contributing's tests page, under Where the range checks run.
func TestStressWhere(t *testing.T) {
	f, _ := newModule(t, nil)
	f.commit("feat", nil)
	pr, push := github{Actions: true, Event: "pull_request"}, github{Actions: true, Event: pushEvent}
	for _, tc := range []struct {
		name             string
		goos, onMain     string
		github           github
		branch           string // the branch HEAD is on, feat when ""
		dirty            bool
		subtests, stress bool
	}{
		{name: "a Linux gate, a branch", goos: "linux", onMain: "0", subtests: true, stress: true},
		{name: "a Linux gate, main", goos: "linux", onMain: "1"},
		{name: "a Linux checkout, a branch", goos: "linux", subtests: true, stress: true},
		{name: "a Linux checkout, main", goos: "linux", branch: "main"},
		{name: "a Linux checkout, a new branch's first gate", goos: "linux", branch: "main", dirty: true, subtests: true, stress: true},
		{name: "a macOS gate, a branch", goos: "darwin", onMain: "0", subtests: true},
		{name: "a macOS gate, main", goos: "darwin", onMain: "1", subtests: true},
		{name: "CI on Linux, a pull request", goos: "linux", github: pr, subtests: true},
		{name: "CI on Linux, a push", goos: "linux", github: push},
		{name: "CI on macOS, a pull request", goos: "darwin", github: pr, subtests: true},
		{name: "CI on macOS, a push", goos: "darwin", github: push},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.git("checkout", "-q", cmp(tc.branch, "feat"))
			if tc.dirty {
				f.write(map[string]string{"new": ""})
				defer func() { _ = os.Remove(filepath.Join(f.dir, "new")) }()
			}
			e := f.env()
			e.GOOS, e.OnMain, e.GitHub = tc.goos, tc.onMain, tc.github
			for check, want := range map[string]bool{subtestsCheck: tc.subtests, stressCheck: tc.stress} {
				if why, err := due(t.Context(), e, check); err != nil || (why == "") != want {
					t.Errorf("%s: %q, %v; want it to run: %v", check, why, err, want)
				}
			}
		})
	}
	e := f.env()
	f.git("checkout", "-q", "feat")
	f.git("branch", "-q", "-D", "main")
	for _, onMain := range []string{"", "yes"} {
		e.OnMain = onMain
		if why, err := due(t.Context(), e, stressCheck); err == nil {
			t.Errorf("told %q, with no main: %q, want an error", onMain, why)
		} else {
			assertHolds(t, "the error", err.Error(), "DEVVM_TEST_ON_MAIN")
		}
	}
}

// TestShuffledRuns checks that every run of the tests is shuffled, by what
// scripts/test.sh passes to each, and that a shuffled run finds a test that
// passes only after another.
func TestShuffledRuns(t *testing.T) {
	script, err := os.ReadFile("../../scripts/test.sh")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(script), "\ncommon=(-shuffle=on ") {
		t.Error("scripts/test.sh's common flags aren't shuffled: common=(-shuffle=on …)")
	}
	for line := range strings.Lines(string(script)) {
		if strings.Contains(line, "gotestsum") && !strings.HasPrefix(line, "#") && !strings.Contains(line, `"${common[@]}"`) {
			t.Errorf("scripts/test.sh runs tests without its common flags: %s", line)
		}
	}
	f, _ := newModule(t, map[string]string{"a/a_test.go": "package a\n\nimport \"testing\"\n\nvar ran bool\n\nfunc TestA(t *testing.T) { ran = true }\n\n" +
		"func TestB(t *testing.T) {\n\tif !ran {\n\t\tt.Error(\"before TestA\")\n\t}\n}\n"})
	inOrder := func(order string) error {
		return goTestIn(t.Context(), f.dir, nil, &strings.Builder{}, "-count=1", "-shuffle="+order, "./a")
	}
	if err := inOrder("off"); err != nil {
		t.Errorf("in order: %v", err)
	}
	// A seed's order is fixed, so the same one fails on each run.
	for seed := 1; seed <= 64; seed++ {
		if inOrder(fmt.Sprint(seed)) != nil {
			return
		}
	}
	t.Errorf("no seed up to 64 runs TestB first with %s", runtime.Version())
}
